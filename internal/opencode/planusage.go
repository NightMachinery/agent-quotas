package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// SourcePlanUsage is the snapshot source of a seat read from its plan's
// usage (Alibaba's CLI).
const SourcePlanUsage = "plan-usage"

// An Alibaba Token Plan's quota is visible to a console login only, not to
// its API key. Alibaba's own CLI (npm bailian-cli, the bl command) shows it
// with a documented command, "bl usage token-plan --output json", once signed
// in: https://www.alibabacloud.com/help/en/model-studio/cli/usage-quota. Its
// JSON has a pair of fields per quota window, per<N><Hour|Day|Week|Month>
// Percentage (the used share, 0 to 1) and ...ResetTime (Unix milliseconds),
// and hasQuotaData, false when the plan returned no usage ratio.

var planWindowField = regexp.MustCompile(`^per(\d+)(Hour|Day|Week|Month)(Percentage|ResetTime)$`)

// PlanWindow is one quota window of a plan.
type PlanWindow struct {
	Count    int
	Unit     string // Hour, Day, Week or Month
	Used     *float64
	ResetsAt *float64 // Unix seconds
}

// Name is how the window is called on a card: "monthly", "5h", "weekly".
func (w PlanWindow) Name() string {
	switch {
	case w.Count == 1 && w.Unit == "Month":
		return "monthly"
	case w.Count == 1 && w.Unit == "Week":
		return "weekly"
	case w.Count == 1 && w.Unit == "Day":
		return "daily"
	case w.Unit == "Hour":
		return strconv.Itoa(w.Count) + "h"
	}
	return strconv.Itoa(w.Count) + "-" + strings.ToLower(w.Unit)
}

var unitHours = map[string]int{"Hour": 1, "Day": 24, "Week": 24 * 7, "Month": 24 * 30}

// ParsePlanUsage reads bl's JSON. ok is false when it holds no usage ratio.
func ParsePlanUsage(data []byte) (windows []PlanWindow, ok bool, err error) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, false, fmt.Errorf("bl usage: not JSON: %w", err)
	}
	byKey := map[string]*PlanWindow{}
	for field, v := range raw {
		m := planWindowField.FindStringSubmatch(field)
		f, isNum := v.(float64)
		if m == nil || !isNum {
			continue
		}
		key := m[1] + m[2]
		w := byKey[key]
		if w == nil {
			n, _ := strconv.Atoi(m[1])
			w = &PlanWindow{Count: n, Unit: m[2]}
			byKey[key] = w
		}
		if m[3] == "Percentage" {
			used := 100 * f
			w.Used = &used
		} else if f > 0 {
			at := f / 1000
			w.ResetsAt = &at
		}
	}
	for _, w := range byKey {
		if w.Used != nil {
			windows = append(windows, *w)
		}
	}
	sort.Slice(windows, func(i, j int) bool {
		return windows[i].Count*unitHours[windows[i].Unit] < windows[j].Count*unitHours[windows[j].Unit]
	})
	return windows, len(windows) > 0, nil
}

// IsTokenPlan reports whether a provider is an Alibaba Token Plan, whose
// usage bl can read: its base URL is a token-plan host of Model Studio.
func IsTokenPlan(p Provider) bool {
	u, err := url.Parse(p.BaseURL)
	return err == nil && strings.HasPrefix(u.Host, "token-plan.") && strings.HasSuffix(u.Host, ".aliyuncs.com")
}

// errNoBl means bl is not installed (or is turned off): not an error to show.
var errNoBl = errors.New("bl is not installed")

// errBlSignedOut means bl has no console login: the user can sign it in
// (LoginAlibabaCLI).
var errBlSignedOut = errors.New("Alibaba's CLI (bl) is not signed in")

// blAuthExit is bl's exit code for a missing or expired login.
const blAuthExit = 3

// readPlanUsage runs bl. Its account is bl's own login, so it reads the
// plan of whoever signed bl in on this machine.
func (r *Reader) readPlanUsage(ctx context.Context) ([]PlanWindow, bool, error) {
	bin := r.cfg.OpenCode.BlBinary
	if bin == "" || bin == "-" {
		return nil, false, errNoBl
	}
	path, err := r.lookPath(bin)
	if err != nil {
		return nil, false, errNoBl
	}
	res, err := r.runner.Run(ctx, procx.Cmd{Argv: []string{path, "usage", "token-plan", "--output", "json"},
		Timeout: 30 * time.Second})
	if err != nil {
		// bl prints its error as JSON on stderr under --output json (stdout
		// is read too, in case that changes).
		var e struct {
			Error struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if (json.Unmarshal(bytes.TrimSpace(res.Stderr), &e) == nil || json.Unmarshal(bytes.TrimSpace(res.Stdout), &e) == nil) &&
			e.Error.Message != "" {
			if e.Error.Code == blAuthExit {
				return nil, false, fmt.Errorf("%w: %s", errBlSignedOut, clipText(e.Error.Message))
			}
			return nil, false, fmt.Errorf("bl usage token-plan: %s", clipText(e.Error.Message))
		}
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = err.Error()
		}
		if i := strings.IndexByte(msg, '\n'); i > 0 {
			msg = msg[:i]
		}
		return nil, false, fmt.Errorf("bl usage token-plan: %s", clipText(msg))
	}
	return ParsePlanUsage(res.Stdout)
}

func (r *Reader) lookPath(bin string) (string, error) {
	if r.lookPathFn != nil {
		return r.lookPathFn(bin)
	}
	return exec.LookPath(bin)
}

// applyPlanUsage sets the verdict from the plan's own quota windows: blocked
// while one is used up, until its reset. It is the plan's live reading, so
// it outranks what OpenCode's turns suggest.
func applyPlanUsage(snap *model.Snapshot, windows []PlanWindow) {
	snap.Source = SourcePlanUsage
	snap.Verdict = model.Usable
	var until []float64
	for _, w := range windows {
		mw := model.Window{Key: "plan-" + strings.ToLower(strconv.Itoa(w.Count)+w.Unit), Family: "Token Plan",
			Window: w.Name(), Label: "Token Plan " + w.Name() + " quota", Scope: model.ScopeAccount,
			UsedPercent: fp(clamp(*w.Used)), ResetsAt: w.ResetsAt, Blocking: *w.Used >= 100}
		snap.Windows = append(snap.Windows, mw)
		if mw.Blocking {
			snap.Verdict = model.Blocked
			snap.BlockedReasons = append(snap.BlockedReasons, "Token Plan "+w.Name()+" quota used up")
			if w.ResetsAt != nil {
				until = append(until, *w.ResetsAt)
			}
		}
	}
	if len(until) > 0 && len(until) == len(snap.BlockedReasons) {
		latest := until[0]
		for _, u := range until {
			latest = max(latest, u)
		}
		snap.BlockedUntil = &latest
	}
}
