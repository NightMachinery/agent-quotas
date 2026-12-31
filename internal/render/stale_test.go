package render

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A kept Codex reading says how old it is and why, and which window has
// reset since; it is not an error.
func TestStaleCodexReading(t *testing.T) {
	env := Envelope{Agent: "codex", Report: json.RawMessage(`{"authFiles": [{"ok": true, "alias": "a", "quota": {"windows": [
	  {"windowDurationMins": 300, "usedPercent": 88, "resetsAt": 1699999000},
	  {"windowDurationMins": 10080, "usedPercent": 12, "resetsAt": 1700300000}]}}]}`),
		Stale: map[string]StaleReading{"a": {FetchedAt: goldenNow - 1200, Reason: "timed out"}}}
	got, err := agentStatusJSON([]Envelope{env}, time.Unix(goldenNow, 0), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, want := range []string{`(stale)`, `Last read 20m ago; reading it again failed: timed out`,
		`5h: has reset since that reading`, `"state": "ready"`} {
		if !strings.Contains(text, want) {
			t.Errorf("%q missing in %s", want, text)
		}
	}
	if strings.Contains(text, "weekly: has reset") {
		t.Error("the weekly window has not reset")
	}
}
