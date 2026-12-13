package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// primeRunner fakes `codex exec`: it records the call, refreshes the login
// in the isolated home and prints a completed turn.
type primeRunner struct {
	calls   [][]string
	refresh string
}

func (p *primeRunner) Run(ctx context.Context, c procx.Cmd) (procx.Result, error) {
	p.calls = append(p.calls, c.Argv)
	if p.refresh != "" {
		_ = os.WriteFile(filepath.Join(c.Dir, "auth.json"), []byte(p.refresh), 0o600)
	}
	out := `{"type":"thread.started"}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":18225,"cached_input_tokens":0,"output_tokens":5}}` + "\n"
	return procx.Result{Stdout: []byte(out)}, nil
}

// rateWith is a reading whose 5h window has not started (0%, reset a full
// window away) and whose weekly one has.
func rateWith(now time.Time) string {
	five := now.Add(300 * time.Minute).Unix()
	week := now.Add(72 * time.Hour).Unix()
	w := fmt.Sprintf(`{"limitId":"codex","primary":{"usedPercent":0,"windowDurationMins":300,"resetsAt":%d},"secondary":{"usedPercent":7,"windowDurationMins":10080,"resetsAt":%d}}`, five, week)
	return `{"rateLimits":` + w + `,"rateLimitsByLimitId":{"codex":` + w + `}}`
}

func TestPrimeUnstartedWindow(t *testing.T) {
	e := setup(t)
	old := authJSON(t, "r1", "2026-09-01T00:00:00Z")
	fresh := authJSON(t, "r2", "2026-09-10T00:00:00Z")
	write(t, filepath.Join(e.codexHome, "auth_alpha.json"), old)
	l := &fakeLauncher{respond: func(home string) (func(string, *obj) []string, string) {
		return okHandler(rateWith(goldenNow)), ""
	}}
	r := newTestReader(e, l)
	run := &primeRunner{refresh: fresh}
	r.run = run
	r.Prime = true
	r.PrimeLog = filepath.Join(e.home, "primes.jsonl")
	e.cfg.Codex.Prime, e.cfg.Codex.PrimeModel = "all", "gpt-6-luna"
	refs, _ := r.Accounts(context.Background())

	if _, err := r.Read(context.Background(), refs[0], model.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(run.calls) != 1 {
		t.Fatalf("calls = %v", run.calls)
	}
	argv := strings.Join(run.calls[0], " ")
	if !strings.Contains(argv, "exec --skip-git-repo-check --ephemeral --json -s read-only -m gpt-6-luna") {
		t.Errorf("argv = %s", argv)
	}
	if b, _ := os.ReadFile(filepath.Join(e.codexHome, "auth_alpha.json")); string(b) != fresh {
		t.Errorf("refreshed login not saved")
	}
	b, _ := os.ReadFile(r.PrimeLog)
	var rec PrimeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("log %q: %v", b, err)
	}
	if !rec.OK || rec.Account != "codex:alpha" || strings.Join(rec.Windows, ",") != "5h" || rec.InputTokens != 18225 ||
		strings.Join(rec.Saved, ",") != "~/.codex/auth_alpha.json" {
		t.Errorf("record = %+v", rec)
	}

	// The reads just after it do not prime again.
	if _, err := r.Read(context.Background(), refs[0], model.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(run.calls) != 1 {
		t.Errorf("primed again within the cool-down: %d calls", len(run.calls))
	}
}

func TestUnstartedWindows(t *testing.T) {
	now := goldenNow
	f := func(v float64) *float64 { return &v }
	win := func(name string, mins, used float64, resetIn time.Duration) model.Window {
		return model.Window{Key: fmt.Sprintf("codex-%d", int(mins)), Window: name, Scope: "account",
			UsedPercent: f(used), WindowMinutes: f(mins), ResetsAt: f(float64(now.Add(resetIn).Unix()))}
	}
	s := model.Snapshot{Verdict: model.Usable, Windows: []model.Window{
		win("5h", 300, 0, 300*time.Minute),
		win("weekly", 10080, 0, 10080*time.Minute-time.Minute),
	}}
	if got := strings.Join(unstartedWindows(s, "all", now), ","); got != "5h,weekly" {
		t.Errorf("all = %s", got)
	}
	if got := strings.Join(unstartedWindows(s, "weekly", now), ","); got != "weekly" {
		t.Errorf("weekly = %s", got)
	}
	if got := unstartedWindows(s, "off", now); got != nil {
		t.Errorf("off = %v", got)
	}
	// Started: some use, or the reset is already nearer than a full window.
	s.Windows = []model.Window{win("5h", 300, 0, 290*time.Minute), win("weekly", 10080, 1, 10080*time.Minute)}
	if got := unstartedWindows(s, "all", now); got != nil {
		t.Errorf("started = %v", got)
	}
	// A model's own window (codex_bengalfox) is not the account's.
	m := win("5h", 300, 0, 300*time.Minute)
	m.Key, m.Scope = "codex_bengalfox-300", "model"
	s.Windows = []model.Window{m}
	if got := unstartedWindows(s, "all", now); got != nil {
		t.Errorf("model window = %v", got)
	}
}

func TestPrimeSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.jsonl")
	at := float64(goldenNow.Unix())
	for _, r := range []PrimeRecord{
		{At: at, Windows: []string{"5h", "weekly"}, OK: true, InputTokens: 100, OutputTokens: 5},
		{At: at + 86400, Windows: []string{"5h"}, OK: true, InputTokens: 100, OutputTokens: 5},
		{At: at + 2*86400, Windows: []string{"5h"}, InputTokens: 0, Error: "x"},
	} {
		if err := appendJSONL(path, r); err != nil {
			t.Fatal(err)
		}
	}
	out, err := PrimeSummary(path, goldenNow.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(flat, "(2.0 days)") || !strings.Contains(flat, "5h only 2 primes (1 failed), 100 input + 5 output tokens, 50 input tokens/day") ||
		!strings.Contains(flat, "weekly (and 5h) 1 primes (0 failed)") {
		t.Errorf("summary:\n%s", out)
	}
}
