package main

import (
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// shortDuration renders d with at most two units ("1h 25m", "4d 7h", "12m").
func shortDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(math.Round(d.Seconds()))
	days, s := s/86400, s%86400
	hours, s := s/3600, s%3600
	mins := s / 60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	case mins > 0:
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%ds", s%60)
}

// writeStatus prints the compact account listing of `agent-quotas status`.
func writeStatus(w io.Writer, doc model.Document, now time.Time) {
	idWidth := 0
	for _, s := range doc.Accounts {
		if len(s.ID) > idWidth {
			idWidth = len(s.ID)
		}
	}
	for _, s := range doc.Accounts {
		head := fmt.Sprintf("%-*s  %-10s", idWidth, s.ID, s.Verdict)
		var meta []string
		if s.Label != "" && s.Label != s.Name {
			meta = append(meta, s.Label)
		}
		if s.Plan != nil && *s.Plan != "" {
			meta = append(meta, *s.Plan)
		}
		if s.Active != nil && *s.Active {
			meta = append(meta, "active")
		}
		src := s.Source
		if s.FetchedAt != nil {
			src += " " + shortDuration(now.Sub(model.Time(*s.FetchedAt))) + " ago"
		}
		if s.Stale {
			src += " (stale)"
		}
		if strings.TrimSpace(src) != "" {
			meta = append(meta, src)
		}
		if s.Verdict == model.Blocked && s.BlockedUntil != nil {
			meta = append(meta, "until "+model.Time(*s.BlockedUntil).Local().Format("Mon 15:04")+
				" (in "+shortDuration(model.Time(*s.BlockedUntil).Sub(now))+")")
		}
		fmt.Fprintln(w, strings.TrimRight(head+"  "+strings.Join(meta, "  "), " "))
		if c := s.Credit; c != nil {
			line := fmt.Sprintf("    credit left  $%.2f of $%.2f", c.Remaining, c.Total)
			var spent []string
			for _, p := range []struct {
				label string
				v     *float64
			}{{"today", c.SpentToday}, {"this week", c.SpentWeek}, {"this month", c.SpentMonth}} {
				if p.v != nil {
					spent = append(spent, fmt.Sprintf("%s $%.2f", p.label, *p.v))
				}
			}
			if len(spent) > 0 {
				line += "  (spent " + strings.Join(spent, ", ") + ", UTC)"
			}
			fmt.Fprintln(w, line)
		}
		if s.Provider == model.OpenCode && s.Verdict == model.Blocked {
			for _, r := range s.BlockedReasons {
				fmt.Fprintf(w, "  ! %s\n", r)
			}
		}
		newest := 0.0
		for _, win := range s.Windows {
			if win.CapturedAt != nil && *win.CapturedAt > newest {
				newest = *win.CapturedAt
			}
		}
		for _, win := range s.Windows {
			used := "   ?"
			if win.UsedPercent != nil {
				used = fmt.Sprintf("%3.0f%%", *win.UsedPercent)
			}
			reset := ""
			if win.ResetsAt != nil {
				reset = "resets in " + shortDuration(model.Time(*win.ResetsAt).Sub(now))
			}
			mark := " "
			if win.Blocking {
				mark = "!"
			}
			line := fmt.Sprintf("  %s %-16s %-7s %s  %s", mark, clip(win.Family, 16), clip(win.Window, 7), used, reset)
			if old := oldReading(win.CapturedAt, newest, now); old != "" {
				line = fmt.Sprintf("%-50s  %s", line, old)
			}
			fmt.Fprintln(w, strings.TrimRight(line, " "))
		}
		if s.Error != nil {
			fmt.Fprintf(w, "  error: %s\n", *s.Error)
		}
		for _, n := range s.Notes {
			if n.Severity != model.Info {
				fmt.Fprintf(w, "  %s: %s\n", n.Severity, n.Text)
			}
		}
	}
}

// oldReadingS is how much older than the account's newest reading a
// window's own reading must be to say its age on its line.
const oldReadingS = 3600

// oldReading is "read 2d ago" for a window read over oldReadingS before the
// account's newest reading, else "".
func oldReading(captured *float64, newest float64, now time.Time) string {
	if captured == nil || newest-*captured <= oldReadingS {
		return ""
	}
	return "read " + shortDuration(now.Sub(model.Time(*captured))) + " ago"
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
