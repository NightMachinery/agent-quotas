package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/pause"
)

func reserveSnap(id string, now time.Time, windows ...model.Window) model.Snapshot {
	at := model.Unix(now)
	return model.Snapshot{ID: id, Verdict: model.Usable, Windows: windows, FetchedAt: &at}
}

func window(name, scope string, used float64, resets time.Time) model.Window {
	at := model.Unix(resets)
	return model.Window{Window: name, Scope: scope, UsedPercent: &used, ResetsAt: &at}
}

func TestReservePast(t *testing.T) {
	now := time.Unix(4000000000, 0)
	later, ended := now.Add(time.Hour), now.Add(-time.Second)
	entries := []ReserveEntry{
		{Account: "codex:a", Window: "5h", Percent: 0, Until: &ended}, // over: the next one counts
		{Account: "codex:a", Window: "weekly", Percent: 20},
		{Account: "codex:b", Percent: 0},
		{Account: "codex:all", Percent: 10},
	}
	for _, c := range []struct {
		name string
		snap model.Snapshot
		why  string
		near bool
	}{
		{"past", reserveSnap("codex:a", now, window("weekly", "account", 81, later), window("5h", "account", 50, later)), "weekly at 81%, past the 20% kept", false},
		{"all counts for the other window", reserveSnap("codex:a", now, window("5h", "account", 90, later)), "5h at 90%, past the 10% kept", false},
		{"its own entry beats all", reserveSnap("codex:b", now, window("5h", "account", 99, later)), "", false},
		{"another provider", reserveSnap("claude:work", now, window("5h", "account", 99, later)), "", false},
		{"one model's window", reserveSnap("codex:c", now, window("weekly", "model", 99, later)), "", false},
		{"near", reserveSnap("codex:c", now, window("5h", "account", 86, later)), "", true},
		{"reset since the reading", reserveSnap("codex:c", now, window("5h", "account", 95, ended)), "", true},
	} {
		got, near := past(entries, c.snap, now)
		why := ""
		if got != nil {
			why = got.Why
		}
		if why != c.why || near != c.near {
			t.Errorf("%s: %q near %v, want %q near %v", c.name, why, near, c.why, c.near)
		}
	}
}

// reserveRig is a pauseRig whose account keeps 10% of its week.
func reserveRig(t *testing.T) *pauseRig {
	r := newPauseRig(t)
	r.cfg.Paseo.Homes = []string{r.home}
	r.cfg.Paseo.RegistrationsDir = filepath.Join(r.home, "..", "registrations")
	r.autoContinue(true)
	holds := newHoldSet()
	holds.now = r.clock
	r.quotas.holds = holds
	r.eng.Quotas = r.quotas
	res, err := openReserve(filepath.Join(r.home, "..", "reserve.json"))
	if err != nil {
		t.Fatal(err)
	}
	res.now, res.holds = r.clock, holds
	res.ids = func() []string { return []string{"claude:default"} }
	res.snap = func(ctx context.Context, id string, age time.Duration) (model.Snapshot, error) {
		if age > 0 {
			r.fresh++
		}
		s, err := r.quotas.snap(ctx, id, age)
		at := model.Unix(r.now.Add(-time.Minute))
		s.FetchedAt = &at
		return s, err
	}
	r.reserve = res
	r.keep(ReserveEntry{Account: "claude:default", Percent: 10})
	return r
}

func (r *pauseRig) keep(entries ...ReserveEntry) {
	r.t.Helper()
	if err := r.reserve.set(entries); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pauseRig) autoContinue(on bool) {
	r.t.Helper()
	dir := r.cfg.Paseo.RegistrationsDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"agent_id": pausedAgent, "home": r.home, "enabled": on})
	if err := os.WriteFile(filepath.Join(dir, "a.json"), data, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pauseRig) runs(on bool) {
	r.status = map[bool]string{true: "running", false: "idle"}[on]
	r.agent(`,"lastStatus":"` + r.status + `"`)
}

func TestReservePausesAndResumes(t *testing.T) {
	r := reserveRig(t)
	r.runs(true)
	if r.after(0); r.how() != "paused" || r.stops != 1 {
		t.Fatal(r.how(), r.stops, r.log.String())
	}
	x, _ := r.store.Get(pausedAgent)
	if x.Why != pause.WhyReserve || !x.Until.Clear || !x.Stopped || x.Account != "claude:default" || !strings.Contains(x.Detail, "weekly at 96%, past the 10% kept") {
		t.Fatalf("%+v", x)
	}
	if !r.quotas.holds.held("claude:default") || len(r.reserve.document().Reached) != 1 {
		t.Fatal("the account is not held")
	}
	// Interrupted, it waits; something wakes it, and it is stopped again.
	r.runs(false)
	if r.after(time.Minute); r.how() != "paused" || r.stops != 1 || len(r.sent) != 0 {
		t.Fatal(r.how(), r.stops, r.sent)
	}
	r.runs(true)
	if r.after(time.Minute); r.how() != "paused" || r.stops != 2 {
		t.Fatal(r.how(), r.stops)
	}
	r.runs(false)
	// The window resets.
	r.set(2, r.now.Add(7*24*time.Hour))
	if r.after(time.Minute); r.how() != pause.EndResumed || len(r.sent) != 1 || !strings.Contains(r.sent[0], "kept for the user (claude:default: weekly at 96%") {
		t.Fatal(r.how(), r.sent, r.log.String())
	}
	if r.quotas.holds.held("claude:default") {
		t.Fatal("still held")
	}
}

func TestReserveEndsWithItsEntry(t *testing.T) {
	r := reserveRig(t)
	r.runs(true)
	r.after(0)
	r.runs(false)
	r.keep() // the user turned it off
	if r.after(time.Minute); r.how() != pause.EndResumed {
		t.Fatal(r.how(), r.log.String())
	}
}

func TestReserveLeavesIdleAgentsAndOtherAccounts(t *testing.T) {
	r := reserveRig(t)
	if r.after(0); r.how() != "0 paused, 0 ended" || r.stops != 0 {
		t.Fatal(r.how(), r.stops)
	}
	// Its stored record is behind: Paseo says that its turn has ended.
	r.runs(true)
	r.status = "idle"
	if r.after(time.Minute); r.how() != "0 paused, 0 ended" || r.stops != 0 {
		t.Fatal(r.how(), r.stops)
	}
	r.runs(true)
	r.keep(ReserveEntry{Account: "claude:work", Percent: 10})
	if r.after(time.Minute); r.how() != "0 paused, 0 ended" || r.stops != 0 {
		t.Fatal(r.how(), r.stops)
	}
}

func TestReserveWaitsWithAutoContinueOff(t *testing.T) {
	r := reserveRig(t)
	r.autoContinue(false)
	r.runs(true)
	r.after(0)
	r.runs(false)
	r.set(2, r.now.Add(7*24*time.Hour))
	r.after(time.Minute)
	if x, _ := r.store.Get(pausedAgent); r.how() != "paused" || !x.Waiting || len(r.sent) != 0 {
		t.Fatalf("%s %+v", r.how(), x)
	}
	r.set(95, r.now.Add(7*24*time.Hour))
	r.after(time.Minute)
	if x, _ := r.store.Get(pausedAgent); x.Waiting {
		t.Fatal("waits for the user while its account is past the reserve again")
	}
	r.set(2, r.now.Add(7*24*time.Hour))
	r.autoContinue(true)
	if r.after(time.Minute); r.how() != pause.EndResumed {
		t.Fatal(r.how())
	}
}

// The user's own pause outlasts the reserve's interest in the agent.
func TestReserveKeepsAUserPause(t *testing.T) {
	r := reserveRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.runs(true) // a child's finish notice woke it
	r.after(time.Minute)
	if x, _ := r.store.Get(pausedAgent); r.stops != 1 || x.Why != pause.WhyUser || x.Until.Window != "weekly" {
		t.Fatalf("%d stops, %+v", r.stops, x)
	}
}

func TestReserveReadsNearTheLine(t *testing.T) {
	r := reserveRig(t)
	r.runs(true)
	r.set(84, r.now.Add(time.Hour))
	if r.after(0); r.fresh != 0 {
		t.Fatal("read again far from the line")
	}
	r.set(86, r.now.Add(time.Hour))
	if r.after(0); r.fresh != 1 || r.stops != 0 {
		t.Fatal(r.fresh, r.stops)
	}
}

// A failed stop is tried again at the next round.
func TestReserveStopFails(t *testing.T) {
	r := reserveRig(t)
	r.runs(true)
	r.stopErr = errors.New("no")
	r.after(0)
	r.stopErr = nil
	r.after(time.Minute)
	if x, _ := r.store.Get(pausedAgent); r.stops != 2 || !x.Stopped {
		t.Fatalf("%d %+v", r.stops, x)
	}
}

func TestReserveIsKeptOnDiskAndLapses(t *testing.T) {
	r := reserveRig(t)
	again, err := openReserve(r.reserve.path)
	if err != nil {
		t.Fatal(err)
	}
	again.now = r.clock
	if doc := again.document(); len(doc.Entries) != 1 || doc.Entries[0].Percent != 10 {
		t.Fatalf("%+v", doc)
	}
	if again.known() {
		t.Fatal("knows the accounts before its first check")
	}
	r.now = r.now.Add(reserveTTL)
	if doc := again.document(); len(doc.Entries) != 0 {
		t.Fatalf("has not lapsed: %+v", doc)
	}
	if err := validReserve([]ReserveEntry{{Account: "codex:a", Percent: 60}}); err == nil {
		t.Fatal("accepted 60%")
	}
	if err := validReserve([]ReserveEntry{{Account: "codex", Percent: 6}}); err == nil {
		t.Fatal("accepted no account")
	}
}

func TestSetReserveAsksForACheckOnlyWhenChanged(t *testing.T) {
	r := reserveRig(t)
	kicked := func() bool {
		select {
		case <-r.reserve.kick:
			return true
		default:
			return false
		}
	}
	if !kicked() {
		t.Fatal("the first entries asked for no check")
	}
	r.keep(ReserveEntry{Account: "claude:default", Percent: 10})
	if kicked() {
		t.Fatal("the same entries asked for a check")
	}
	r.keep(ReserveEntry{Account: "claude:default", Percent: 20})
	if !kicked() {
		t.Fatal("new entries asked for no check")
	}
}

// Rotation moved the login while a Codex agent was paused: it is restarted,
// so that it loads the new one, and resumed, though its old account is still
// past the reserve.
func TestReserveCodexMovedAccount(t *testing.T) {
	r := reserveRig(t)
	codexHome := filepath.Join(r.home, "..", ".codex")
	r.cfg.Codex.Homes = []config.CodexHome{{Name: "default", CodexHome: codexHome}}
	login := func(alias string) { codexLogin(t, codexHome, alias) }
	login("one")
	r.provider = "codex"
	r.reserve.ids = func() []string { return []string{"codex:one"} }
	r.keep(ReserveEntry{Account: "codex:one", Percent: 10})
	r.runs(true)
	if r.after(0); r.how() != "paused" {
		t.Fatal(r.how(), r.log.String())
	}
	r.runs(false)
	if r.after(time.Minute); r.how() != "paused" || r.reloads != 0 {
		t.Fatal(r.how(), r.reloads)
	}
	login("two")
	if r.after(time.Minute); r.how() != pause.EndResumed || r.reloads != 1 || len(r.sent) != 1 {
		t.Fatal(r.how(), r.reloads, r.sent, r.log.String())
	}
}

// codexLogin makes alias's made-up login the one in use in a test's own
// Codex home.
func codexLogin(t *testing.T, home, alias string) {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth." + alias + ".json", "auth.json"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(`{"login":"`+alias+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
