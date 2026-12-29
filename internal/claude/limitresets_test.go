package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

const usageWithResets = `{"limits":[{"kind":"weekly_all","percent":100,"resets_at":1800300000}],
 "cedar_ember":{"eligible":true,"next_grant_id":"holiday","grants":[
  {"id":"holiday","label":"Full  reset","resets_left":1,"usable_now":true,"ends_at":"2027-01-20T08:00:00Z","clears":["five_hour","seven_day_overage_included"],"gives_back_weekly":true},
  {"id":"two","label":"","resets_left":2,"ends_at":null,"clears":["seven_day","something_new"]},
  {"id":"gone","label":"Old","resets_left":1,"ends_at":"2020-01-01T00:00:00Z"},
  {"id":"spent","label":"Spent","resets_left":0,"ends_at":"2027-01-20T08:00:00Z"},
  {"id":"Bad id/../x","label":"Odd","resets_left":1}]}}`

func TestLimitResetsListed(t *testing.T) {
	f := newFixture(t)
	f.sec.items[keychainServiceBase+"|someuser"] = oauthItem("tok", 1900000000000, "max")
	f.handler = func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, usageWithResets) }

	// Off, the reader asks as before, as itself, and reads no resets.
	s, err := f.read("default")
	if q := f.seen[0]; err != nil || q.URL.RawQuery != "" || q.Header.Get("User-Agent") != "claude-code/0.0.0-test" {
		t.Fatalf("off: %v %q %q", err, q.URL.RawQuery, q.Header.Get("User-Agent"))
	}

	f.cfg.Claude.LimitResets = true
	os.MkdirAll(filepath.Join(f.home, ".local/bin"), 0o700)
	os.Symlink("/x/claude/versions/2.9.1", filepath.Join(f.home, ".local/bin/claude"))
	s, err = f.read("default")
	if q := f.seen[1]; err != nil || q.URL.RawQuery != "cedar_ember=1" || q.Header.Get("User-Agent") != "claude-cli/2.9.1 (external, cli)" {
		t.Fatalf("on: %v %q %q", err, q.URL.RawQuery, q.Header.Get("User-Agent"))
	}
	if !s.ResetsListed || len(s.Resets) != 2 || s.Resets[0].ID != "holiday" || s.Resets[0].Title != "Full reset" ||
		s.Resets[0].ExpiresAt == nil || s.Resets[1].Title != "Limit reset (2 left)" || s.Resets[1].ExpiresAt != nil {
		t.Fatalf("%v %+v", s.ResetsListed, s.Resets)
	}
	// What it refills; with an unknown window in the list, nothing is said.
	if got := strings.Join(s.Resets[0].Clears, " "); got != "session weekly_scoped weekly_scoped_share" || s.Resets[1].Clears != nil {
		t.Fatalf("clears: %q %q", got, s.Resets[1].Clears)
	}

	// Refused, or silent about them: what the owner entered still counts.
	for _, body := range []string{`{"limits":[],"cedar_ember":{"eligible":false,"ineligible_reason":"surface","grants":[]}}`, `{"limits":[]}`} {
		f.handler = func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }
		if s, _ = f.read("default"); s.ResetsListed || s.Resets != nil {
			t.Fatalf("%s: %+v", body, s.Resets)
		}
		if refused := strings.Contains(body, "surface"); refused != (s.ResetsWhyNot == "surface") || refused != strings.Contains(string(mustJSON(s.Notes)), "limit resets (surface)") {
			t.Fatalf("%s: %q %+v", body, s.ResetsWhyNot, s.Notes)
		}
	}
}

func TestUseLimitReset(t *testing.T) {
	for _, tc := range []struct {
		name, grant, profile, answer string
		status                       int
		sent                         bool
		outcome                      string
		err                          error
	}{
		{name: "spent", grant: "holiday", answer: `{"result":"reset","resets_left":0}`, sent: true, outcome: ResetDone},
		{name: "a repeat", grant: "holiday", answer: `{"result":"already_used"}`, sent: true, outcome: ResetAlready},
		{name: "not at a limit", grant: "holiday", answer: `{"result":"not_limited"}`, sent: true, outcome: ResetNotLimited},
		{name: "an unlisted one is never sent", grant: "other", err: model.ErrResetUnavailable},
		{name: "nor a used one", grant: "spent", err: model.ErrResetUnavailable},
		{name: "nor an odd id", grant: "../x", err: model.ErrResetUnavailable},
		{name: "no organization", grant: "holiday", profile: `{"organization":{"uuid":"a/b"}}`, err: errAny},
		{name: "refused", grant: "holiday", status: 403, answer: `{}`, sent: true, err: errAny},
		{name: "unconfirmed", grant: "holiday", answer: `{"result":"unavailable"}`, sent: true, err: model.ErrResetUnknown},
		{name: "a server error", grant: "holiday", status: 500, answer: `{}`, sent: true, err: model.ErrResetUnknown},
		{name: "an odd answer", grant: "holiday", answer: `<html>`, sent: true, err: model.ErrResetUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.r.API = f.srv.URL
			f.cfg.Claude.LimitResets = true
			f.sec.items[keychainServiceBase+"|someuser"] = oauthItem("tok-secret", 1900000000000, "max")
			posts := 0
			f.handler = func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok-secret" {
					t.Errorf("%s without the login", r.URL)
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /":
					io.WriteString(w, usageWithResets)
				case "GET /api/oauth/profile":
					if tc.profile == "" {
						tc.profile = `{"organization":{"uuid":"org-1"}}`
					}
					io.WriteString(w, tc.profile)
				case "POST /api/organizations/org-1/reset_rate_limits":
					posts++
					var body map[string]string
					json.NewDecoder(r.Body).Decode(&body)
					if len(body) != 3 || body["program"] != "cedar_ember" || body["grant_id"] != tc.grant || body["request_id"] != "key-1" {
						t.Errorf("sent %v", body)
					}
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					io.WriteString(w, tc.answer)
				default:
					t.Errorf("asked for %s %s", r.Method, r.URL)
				}
			}
			got, err := f.r.UseReset(context.Background(), model.AccountRef{ID: "claude:default"}, tc.grant, "key-1")
			if got != tc.outcome || (err != nil) != (tc.err != nil) || tc.err != nil && tc.err != errAny && !errors.Is(err, tc.err) {
				t.Fatalf("%q, %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "tok-secret") {
				t.Fatal("the token is in an error")
			}
			if want := map[bool]int{true: 1}[tc.sent]; posts != want {
				t.Fatalf("%d requests to use it, want %d", posts, want)
			}
		})
	}
	f := newFixture(t)
	if _, err := f.r.UseReset(context.Background(), model.AccountRef{ID: "claude:default"}, "holiday", "k"); err == nil || len(f.seen) != 0 {
		t.Fatal("used with the setting off")
	}
}

var errAny = errors.New("any")
