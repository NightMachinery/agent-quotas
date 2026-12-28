package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/claude"
	"github.com/NightMachinery/agent-quotas/internal/codex"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/resets"
)

type fakeUser struct {
	keys    []string
	outcome string
	err     error
}

func (f *fakeUser) UseReset(_ context.Context, ref model.AccountRef, id, key string) (string, error) {
	f.keys = append(f.keys, key)
	return f.outcome, f.err
}

func TestResetsAPI(t *testing.T) {
	dir := t.TempDir()
	store, _ := resets.Open(filepath.Join(dir, "resets.json"))
	user, claudeUser := &fakeUser{}, &fakeUser{outcome: claude.ResetNotLimited}
	refreshed := 0
	a := &resetsAPI{store: store, users: map[string]resetUser{"codex": user, "claude": claudeUser}, keys: map[string]string{}, logPath: filepath.Join(dir, "used.jsonl"),
		log: log.New(io.Discard, "", 0),
		resolve: func(id string) error {
			if id != "codex:a" && id != "claude:default" {
				return model.ErrUnknownAccount
			}
			return nil
		},
		refresh: func(context.Context, string) { refreshed++ },
		accounts: func(context.Context) []model.Snapshot {
			return []model.Snapshot{{ID: "claude:default", Resets: store.For("claude:default")}, {ID: "codex:a",
				Native: json.RawMessage(`{"rateLimitResetCredits":{"availableCount":1,"credits":[{"id":"RateLimitResetCredit_1","title":"Full reset","status":"available","expiresAt":4000000000}]}}`)}}
		}}
	srv := daemon.NewServer(nil)
	a.handlers(srv)
	do := func(method, path string, body any) (int, string) {
		b, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(b)))
		return w.Code, w.Body.String()
	}
	use := func(account, reset string) (int, string) {
		return do("POST", "/v1/resets/use", UseResetRequest{Account: account, Reset: reset, By: "test"})
	}

	// Every account's unused resets, whoever knows them.
	if _, body := do("GET", "/v1/resets", nil); !strings.Contains(body, `"unused":[{"id":"RateLimitResetCredit_1"`) || !strings.Contains(body, `"account":"codex:a"`) {
		t.Fatalf("unused: %s", body)
	}

	// Refused before anything is asked of Codex.
	for _, bad := range [][3]string{{"agy:m", "x", "only Codex and Claude"}, {"claude:default", "manual-1", "entered by hand"}, {"codex:a", "", "which reset"}, {"codex:b", "x", "unknown"}} {
		if code, body := use(bad[0], bad[1]); code < 400 || !strings.Contains(body, bad[2]) {
			t.Errorf("%v: %d %s", bad, code, body)
		}
	}
	if len(user.keys)+len(claudeUser.keys) != 0 {
		t.Fatal("a refused request reached a provider")
	}
	if code, body := use("claude:default", "holiday"); code != 200 || !strings.Contains(body, `"used":false`) || !strings.Contains(body, "only once the account is at a limit") || len(claudeUser.keys) != 1 {
		t.Fatalf("%d %s", code, body)
	}
	refreshed = 0
	os.Remove(a.logPath)

	// An attempt without an answer keeps its key for the retry; a finished
	// one does not.
	user.err = codex.ErrResetUnknown
	if code, body := use("codex:a", "rc"); code != 502 || !strings.Contains(body, "may or may not") {
		t.Fatalf("%d %s", code, body)
	}
	user.err, user.outcome = nil, codex.ResetDone
	if code, body := use("codex:a", "rc"); code != 200 || !strings.Contains(body, `"used":true`) {
		t.Fatalf("%d %s", code, body)
	}
	user.outcome = codex.ResetNothing
	if _, body := use("codex:a", "rc"); !strings.Contains(body, `"used":false`) || !strings.Contains(body, "kept") {
		t.Fatal(body)
	}
	if k := user.keys; len(k) != 3 || k[0] != k[1] || k[1] == k[2] || len(k[0]) != 36 {
		t.Fatalf("keys: %v", k)
	}
	user.err = codex.ErrResetUnavailable
	if code, _ := use("codex:a", "gone"); code != 404 {
		t.Fatal(code)
	}
	if refreshed != 4 {
		t.Fatalf("refreshed %d times", refreshed)
	}
	if data, _ := os.ReadFile(a.logPath); strings.Count(string(data), "\n") != 4 || !strings.Contains(string(data), `"by":"test"`) {
		t.Fatalf("log: %s", data)
	}

	// Entering one: not for Codex, not without an expiry.
	later := model.F(model.Unix(time.Now().Add(30 * time.Hour)))
	for _, e := range []resets.Entry{{Account: "codex:a", SavedReset: model.SavedReset{ExpiresAt: later}}, {Account: "claude:default"}} {
		if code, _ := do("POST", "/v1/resets", e); code != 400 {
			t.Errorf("%+v: %d", e, code)
		}
	}
	code, body := do("POST", "/v1/resets", resets.Entry{Account: "claude:default", SavedReset: model.SavedReset{Title: "Full reset", ExpiresAt: later}})
	var e resets.Entry
	if json.Unmarshal([]byte(body), &e); code != 200 || !strings.HasPrefix(e.ID, "manual-") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := do("DELETE", "/v1/resets/"+e.ID, nil); code != 200 {
		t.Fatal(code)
	}
	if code, _ := do("DELETE", "/v1/resets/"+e.ID, nil); code != 404 {
		t.Fatal(code)
	}
}

// An agent's session may not spend a reset, whatever flags it passes.
func TestUseResetRefusesAgents(t *testing.T) {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "AI_AGENT", "PASEO_AGENT_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("AGENT_QUOTAS_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	if got := agentMarker(); got != "" {
		t.Fatal(got)
	}
	if code := cmdResets(context.Background(), []string{"use", "codex:a", "rc"}); code != exitUsage {
		t.Fatalf("without --yes: %d", code)
	}
	t.Setenv("PASEO_AGENT_ID", "x")
	if code := cmdResets(context.Background(), []string{"use", "codex:a", "rc", "--yes"}); code != exitFail {
		t.Fatalf("in an agent: %d", code)
	}
}

func TestSeenDropsAUsedReset(t *testing.T) {
	store, _ := resets.Open(filepath.Join(t.TempDir(), "resets.json"))
	if _, err := store.Add("claude:default", "Full reset", model.Unix(time.Now())+9e4); err != nil {
		t.Fatal(err)
	}
	week := func(used float64) model.Snapshot {
		return model.Snapshot{ID: "claude:default", Windows: []model.Window{{Window: "weekly", Scope: model.ScopeAccount, UsedPercent: model.F(used), ResetsAt: model.F(9e9)}}}
	}
	enteredResets{store, log.New(io.Discard, "", 0)}.Seen(week(80), week(0))
	if len(store.List()) != 0 {
		t.Fatal("still listed")
	}
	if _, err := store.Remove("x"); !errors.Is(err, resets.ErrNotFound) {
		t.Fatal(err)
	}
}
