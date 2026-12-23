package codex

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

const rateWithReset = `{"rateLimits":{"limitId":"codex","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1790008400}},` +
	`"rateLimitResetCredits":{"availableCount":1,"credits":[{"id":"rc-1","status":"available","title":"Full reset","grantedAt":1,"expiresAt":1793456000},` +
	`{"id":"rc-old","status":"redeemed","title":"Full reset","grantedAt":1}]}}`

func TestUseReset(t *testing.T) {
	for _, tc := range []struct {
		name, credit, answer string
		sent                 bool
		outcome              string
		err                  error
	}{
		{"used", "rc-1", `{"id":"4","result":{"outcome":"reset"}}`, true, ResetDone, nil},
		{"nothing to reset", "rc-1", `{"id":"4","result":{"outcome":"nothingToReset"}}`, true, ResetNothing, nil},
		{"an unknown id is never sent", "rc-2", "", false, "", ErrResetUnavailable},
		{"nor a used one", "rc-old", "", false, "", ErrResetUnavailable},
		{"an answer it does not know", "rc-1", `{"id":"4","result":{"outcome":"later"}}`, true, "", ErrResetUnknown},
		{"no answer", "rc-1", "", true, "", ErrResetUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			e.cfg.Codex.TimeoutS = 1
			write(t, filepath.Join(e.codexHome, "auth_alpha.json"), authJSON(t, "r", "2026-01-01T00:00:00Z"))
			var params *obj
			l := &fakeLauncher{respond: func(string) (func(string, *obj) []string, string) {
				ok := okHandler(rateWithReset)
				return func(method string, req *obj) []string {
					if method != consumeRequest {
						return ok(method, req)
					}
					params = asObj(req.V("params"))
					if tc.answer == "" {
						return nil
					}
					return []string{tc.answer}
				}, ""
			}}
			outcome, err := newTestReader(e, l).UseReset(context.Background(), model.AccountRef{ID: "codex:alpha"}, tc.credit, "key-1")
			if outcome != tc.outcome || !errors.Is(err, tc.err) {
				t.Fatalf("%q %v", outcome, err)
			}
			if sent := params != nil; sent != tc.sent {
				t.Fatalf("request sent: %v", sent)
			}
			if tc.sent && (params.V("creditId") != "rc-1" || params.V("idempotencyKey") != "key-1") {
				t.Fatalf("params: %s", dumpTight(params))
			}
			if len(l.launches) != 1 || strings.HasPrefix(l.launches[0].codexHome, e.codexHome) {
				t.Fatal("not one isolated session")
			}
		})
	}
	if _, err := newTestReader(setup(t), nil).UseReset(context.Background(), model.AccountRef{ID: "codex:alpha"}, "", "k"); err == nil {
		t.Fatal("a use without an id")
	}
}
