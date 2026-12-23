package resets

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

func reading(used, resetsAt float64) model.Snapshot {
	return model.Snapshot{ID: "claude:default", Windows: []model.Window{
		{Window: "5h", Scope: model.ScopeAccount, UsedPercent: model.F(90), ResetsAt: model.F(1)},
		{Window: "weekly", Scope: model.ScopeAccount, UsedPercent: model.F(used), ResetsAt: model.F(resetsAt)}}}
}

func TestUsed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prev, cur model.Snapshot
		want      bool
	}{
		{"spent", reading(97, 1000), reading(0, 1000), true},
		{"spent, then some use", reading(18, 1000), reading(3, 1000.5), true},
		{"the week turned over", reading(97, 1000), reading(0, 1000+7*86400), false},
		{"a small correction", reading(18, 1000), reading(17, 1000), false},
		{"nearly unused anyway", reading(1, 1000), reading(0, 1000), false},
		{"more use", reading(18, 1000), reading(30, 1000), false},
		{"no reading before", model.Snapshot{}, reading(0, 1000), false},
	} {
		if got := Used(tc.prev, tc.cur); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resets.json")
	now := time.Unix(1_800_000_000, 0)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return now }
	at := func(h float64) float64 { return model.Unix(now) + h*3600 }
	if _, err := s.Add("claude:default", "Full reset", at(-1)); err == nil {
		t.Fatal("an expired reset was entered")
	}
	late, _ := s.Add("claude:default", "Full reset", at(50))
	soon, _ := s.Add("claude:default", "Full reset", at(10))
	s.Add("claude:work", "Full reset", at(5))
	if again, _ := s.Add("claude:default", "Full reset", at(10)); again.ID != soon.ID {
		t.Fatal("entered twice")
	}
	if got := s.For("claude:default"); len(got) != 2 || got[0].ID != soon.ID {
		t.Fatalf("resets: %+v", got)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}

	// A used reset drops the soonest one, and only this account's.
	if _, ok := s.Observe(reading(40, 1000), reading(41, 1000)); ok {
		t.Fatal("dropped without a use")
	}
	if e, ok := s.Observe(reading(40, 1000), reading(0, 1000)); !ok || e.ID != soon.ID {
		t.Fatalf("dropped %+v %v", e, ok)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Now = s.Now
	if got := reopened.List(); len(got) != 2 || got[0].Account != "claude:work" || got[1].ID != late.ID {
		t.Fatalf("reopened: %+v", got)
	}
	now = now.Add(51 * time.Hour)
	if got := reopened.List(); len(got) != 0 {
		t.Fatalf("expired ones listed: %+v", got)
	}
	if _, err := reopened.Remove("nope"); err != ErrNotFound {
		t.Fatal(err)
	}
}
