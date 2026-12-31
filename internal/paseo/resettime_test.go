package paseo

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStatedReset(t *testing.T) {
	failed := time.Date(2026, 12, 31, 13, 20, 0, 0, time.UTC) // 14:20 in Berlin
	for text, want := range map[string]string{
		"You've hit your 5-hour limit · resets 4:30pm (Europe/Berlin)":          "2026-12-31T16:30:00+01:00",
		"You've hit your 5-hour limit · resets 12am (Europe/Berlin)":            "2027-01-01T00:00:00+01:00",
		"You've hit your 5-hour limit · resets 2:20pm (Europe/Berlin)":          "2027-01-01T14:20:00+01:00",
		"You've hit your weekly limit · resets Jan 2 at 3pm (Europe/Berlin)":    "2027-01-02T15:00:00+01:00",
		"You've hit your weekly limit · resets Jan 2, 12:05pm (Europe/Berlin)":  "2027-01-02T12:05:00+01:00",
		"You've hit your weekly limit · resets Dec 31 at 11pm (Europe/Berlin)":  "2026-12-31T23:00:00+01:00",
		"You've hit your 5-hour limit · resets 4:30pm (Nowhere/Special)":        "",
		"You've hit your 5-hour limit · resets 13:75pm (Europe/Berlin)":         "",
		"You've hit your weekly limit · resets Feb 31 at 3pm (Europe/Berlin)":   "",
		"API Error: 429 Rate limited. Please try again later.":                  "",
		"You’ve hit your usage limit. Purchase more credits or try at 9:01 PM.": "",
	} {
		got, ok := statedReset(text, failed)
		if ok != (want != "") || ok && got.Format(time.RFC3339) != want {
			t.Errorf("%s: %v %v, want %q", text, got, ok, want)
		}
	}
}

// With no quota reading, a Claude agent is resumed once the time in its own
// limit message has passed, and not before; a failed retry does not loop.
func TestResumeByStatedResetWithoutAReading(t *testing.T) {
	h := newHarness(t)
	h.config = Obj("agents", Obj("providers", Obj("claude-work",
		Obj("extends", "claude", "label", "Work", "env", Obj("CLAUDE_CONFIG_DIR", h.user+"/.claude-work")))))
	h.writeConfig()
	h.snapshot.Set("Provider", "claude-work")
	h.state.Set("binding", h.binding(h.snapshot))
	h.write()
	h.record.Set("lastError", "You've hit your 5-hour limit · resets 4:30pm (Europe/Berlin)")
	h.record.Set("attentionTimestamp", "2026-12-31T13:16:31Z")
	h.quotas.usable, h.quotas.err = false, errors.New("claude:work: reading is stale: HTTP 429")
	now := time.Date(2026, 12, 31, 15, 31, 0, 0, time.UTC)
	h.e.Now = func() time.Time { return now }

	if s, err := h.e.Tick(context.Background(), h.path); err == nil || len(h.paseo.sent) != 0 {
		t.Fatalf("before the reset settled: %q %v, sent %v", s, err, h.paseo.sent)
	}
	now = now.Add(2 * time.Minute)
	if s := h.tick(); s != StatusSent || len(h.paseo.sent) != 1 {
		t.Fatalf("after the reset: %q, sent %v", s, h.paseo.sent)
	}
	// The retry hits the limit again, with the same clock time in its message:
	// that is tomorrow's, so nothing is sent.
	h.record.Set("attentionTimestamp", "2026-12-31T15:34:00Z")
	now = now.Add(20 * time.Minute)
	if _, err := h.e.Tick(context.Background(), h.path); err == nil || len(h.paseo.sent) != 1 {
		t.Fatalf("a second send: %v %v", err, h.paseo.sent)
	}
	// A reading that says there is no room is believed over the message.
	h.quotas.err = nil
	now = now.Add(48 * time.Hour)
	if s := h.tick(); s != StatusWaitingQuota || len(h.paseo.sent) != 1 {
		t.Fatalf("against a reading: %q %v", s, h.paseo.sent)
	}
}
