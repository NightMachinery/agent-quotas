package pause

import (
	"path/filepath"
	"testing"
	"time"
)

func TestStoreKeepsPausesAcrossOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pauses.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	if err := s.Put(Pause{Agent: "a", Why: WhyUser, Until: Until{Window: "weekly", ResetsAt: &reset}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(Pause{Agent: "b", Why: WhyUser, Until: Until{Window: "monthly"}}); err == nil {
		t.Fatal("an unknown window was accepted")
	}
	if err := s.Put(Pause{Agent: "b", Why: WhyReserve, Until: Until{Clear: true, At: &reset}}); err == nil {
		t.Fatal("two ways to end were accepted")
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Paused("a") || s2.Paused("b") {
		t.Fatal("reopened store lost or invented a pause")
	}
	if _, err := s2.End("a", EndWoken); err != nil {
		t.Fatal(err)
	}
	paused, ended := s2.List()
	if len(paused) != 0 || len(ended) != 1 || ended[0].How != EndWoken || ended[0].Agent != "a" {
		t.Fatalf("after end: %+v %+v", paused, ended)
	}
	if _, err := s2.End("a", EndResumed); err != ErrNotPaused {
		t.Fatalf("ending twice: %v", err)
	}
	if err := s2.Forget("a"); err != nil {
		t.Fatal(err)
	}
	if _, ended := s2.List(); len(ended) != 0 {
		t.Fatal("forget kept an ended pause")
	}
	var nilStore *Store
	if nilStore.Paused("a") {
		t.Fatal("a nil store paused something")
	}
}

func TestResetBetween(t *testing.T) {
	at := time.Date(2026, 12, 31, 18, 50, 0, 0, time.UTC)
	hour := func(h float64) *time.Time { x := at.Add(time.Duration(h * float64(time.Hour))); return &x }
	pct := func(v float64) *float64 { return &v }
	week := 7 * 24.0
	for _, c := range []struct {
		name  string
		until Until
		now   float64
		read  Reading
		want  bool
	}{
		{"its time has not come", Until{Window: "weekly", ResetsAt: hour(19), UsedPercent: pct(96)}, 18, Reading{hour(19), pct(100)}, false},
		{"its time has come, whatever is read", Until{Window: "weekly", ResetsAt: hour(19)}, 19, Reading{}, true},
		{"reset early", Until{Window: "weekly", ResetsAt: hour(19), UsedPercent: pct(96)}, 3, Reading{hour(2 + week), pct(1)}, true},
		{"the same reset, read a little later", Until{Window: "weekly", ResetsAt: hour(19), UsedPercent: pct(96)}, 3, Reading{hour(19.1), pct(95)}, false},
		{"an unused window moves with the clock", Until{Window: "weekly", ResetsAt: hour(week), UsedPercent: pct(0)}, 3, Reading{hour(3 + week), pct(0)}, false},
		{"start unknown, no reset since", Until{Window: "weekly"}, 3, Reading{hour(19), pct(96)}, false},
		{"start unknown, reset since", Until{Window: "weekly"}, 21, Reading{hour(19 + week), pct(3)}, true},
		{"5h, nothing read for its whole length", Until{Window: "5h"}, 5, Reading{}, true},
	} {
		if got := c.until.ResetBetween(at, *hour(c.now), c.read); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
