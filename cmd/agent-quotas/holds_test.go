package main

import (
	"errors"
	"testing"
	"time"
)

// A held account answers "no room" to the Paseo engine until its hold
// lifts: at its Until, when a new set leaves it out, or when the set lapses.
func TestHolds(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	h := newHoldSet()
	h.now = func() time.Time { return now }
	until := now.Add(2 * time.Minute) // within holdTTL
	if lifted := h.replace([]Hold{{Account: "claude:work", Until: &until}, {Account: "codex:cis"}}); len(lifted) != 0 {
		t.Fatalf("lifted on first set: %v", lifted)
	}
	q := quotaAdapter{holds: h}
	if ok, err := q.usable("claude:work", true, nil); ok || err != nil {
		t.Fatalf("held account usable: %v %v", ok, err)
	}
	// Also without a reading: the engine may otherwise go by the reset time in
	// the agent's own limit message.
	if ok, err := q.usable("claude:work", false, errors.New("reading is stale")); ok || err != nil {
		t.Fatalf("held account without a reading: %v %v", ok, err)
	}
	if ok, _ := (quotaAdapter{}).usable("claude:work", true, nil); !ok {
		t.Fatal("an adapter without holds (native) saw the hold")
	}
	if !h.held("codex:cis") || h.held("codex:fm") {
		t.Fatal("held() wrong")
	}

	now = until // claude:work's hold lifts on its own
	if h.held("claude:work") {
		t.Fatal("hold outlived its until")
	}
	if lifted := h.replace([]Hold{{Account: "claude:work", Until: &until}}); len(lifted) != 2 || lifted[1] != "codex:cis" {
		t.Fatalf("lifted: %v", lifted)
	}
	if doc := h.list(); len(doc.Holds) != 0 {
		t.Fatalf("expired hold listed: %+v", doc.Holds)
	}

	h.replace([]Hold{{Account: "codex:fm"}})
	now = now.Add(holdTTL) // the sender stopped sending
	if h.held("codex:fm") || len(h.list().Holds) != 0 {
		t.Fatal("holds outlived the TTL")
	}
}
