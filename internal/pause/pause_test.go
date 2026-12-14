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
