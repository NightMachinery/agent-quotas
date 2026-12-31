package paseo

import (
	"regexp"
	"strings"
	"time"
)

// claudeReset finds the reset time in Claude's own limit message:
// "You've hit your 5-hour limit · resets 4:30pm (Europe/Berlin)", or
// "... weekly limit · resets Nov 23 at 3pm (Europe/Berlin)".
var claudeReset = regexp.MustCompile(`(?i)\bresets\s+(?:([a-z]{3})[a-z]*\.?\s+(\d{1,2})(?:\s+at|,)?\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)\s*\(([^()\s]+)\)`)

// resetSlack is how long after the time in the message a turn is tried: the
// message rounds to the minute, and the limit clears a little late.
const resetSlack = 2 * time.Minute

// statedReset is the reset time a Claude limit message gives, for a turn that
// failed at failed: the first such moment after it. ok is false when the
// message has none.
func statedReset(text string, failed time.Time) (time.Time, bool) {
	m := claudeReset.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	zone, err := time.LoadLocation(m[6])
	if err != nil {
		return time.Time{}, false
	}
	minute := m[4]
	if minute == "" {
		minute = "00"
	}
	clock, err := time.Parse("3:04pm", m[3]+":"+minute+strings.ToLower(m[5]))
	if err != nil {
		return time.Time{}, false
	}
	failed = failed.In(zone)
	at := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, clock.Hour(), clock.Minute(), 0, 0, zone)
	}
	if m[1] == "" {
		t := at(failed.Date())
		if !t.After(failed) {
			t = at(failed.Year(), failed.Month(), failed.Day()+1)
		}
		return t, true
	}
	day, err := time.Parse("Jan 2", m[1]+" "+m[2])
	if err != nil {
		return time.Time{}, false
	}
	t := at(failed.Year(), day.Month(), day.Day())
	if !t.After(failed) {
		t = at(failed.Year()+1, day.Month(), day.Day())
	}
	return t, true
}

// resetPassed reports that the limit which stopped this Claude agent has
// reset by its own message. It stands in for a quota reading that failed: a
// turn that still finds no room fails with a new message and a later time,
// so a wrong guess costs one request, not a loop.
func (e *Engine) resetPassed(record *Object, id Identity) bool {
	if id.Agent != "claude" {
		return false
	}
	text, failed := "", 0.0
	if quotaErrorOf(record) {
		text, _ = record.String("lastError")
		// Not lastActivityAt: it moves for incidental events, and a later
		// failure time would push the reset to the next day.
		failed = parseTime(record.Value("attentionTimestamp"))
	}
	if failed <= 0 {
		if last, err := claudeLastError(record, id.NativeHome, tailBytes); err == nil && last != nil {
			text, failed = last.text, last.at
		}
	}
	if failed <= 0 {
		return false
	}
	at, ok := statedReset(text, time.UnixMilli(int64(failed*1000)))
	return ok && !e.now().Before(at.Add(resetSlack))
}
