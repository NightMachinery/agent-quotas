package main

// What ends a pause on its own, checked every minute: its window's reset or
// its set time (the agent is sent its resume prompt), a person's message in
// the meantime, or the agent being archived or deleted. A pause made by the
// quota reserve (until.clear; reserve.go) ends when the agent's account has
// room again.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/opencode"
	"github.com/NightMachinery/agent-quotas/internal/paseo"
	"github.com/NightMachinery/agent-quotas/internal/pause"
)

const (
	pauseInterval = time.Minute
	// pauseReadingAge: before its time, a pause only looks for an early
	// reset, so the ordinary polls' readings do.
	pauseReadingAge = 15 * time.Minute
	// pauseBlindWait: how long after the reset an unreadable quota holds a
	// resume back.
	pauseBlindWait = 15 * time.Minute
)

// pauseCheck is what the watcher remembers of one pause between rounds.
type pauseCheck struct {
	at    time.Time // the pause it belongs to
	due   time.Time // when its end was first seen
	retry paseo.CheckRetry
	said  string
	ran   int // rounds in a row that found its turn running
}

// watch ends pauses until ctx does.
func (p *pauser) watch(ctx context.Context) {
	checks := map[string]*pauseCheck{}
	ticker := time.NewTicker(pauseInterval)
	defer ticker.Stop()
	var kick chan struct{}
	if p.reserve != nil {
		kick = p.reserve.kick
	}
	for {
		p.round(ctx, checks)
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-ticker.C:
		}
	}
}

func (p *pauser) round(ctx context.Context, checks map[string]*pauseCheck) {
	p.reserveRound(ctx)
	paused, _ := p.store.List()
	seen := map[string]bool{}
	for _, x := range paused {
		if ctx.Err() != nil {
			return
		}
		seen[x.Agent] = true
		c := checks[x.Agent]
		if c == nil || !c.at.Equal(x.At) {
			c = &pauseCheck{at: x.At}
			checks[x.Agent] = c
		}
		now := p.clock()
		if now.Before(c.retry.At) {
			continue
		}
		said, err := p.check(ctx, x, c, now)
		if err != nil {
			c.retry.Failed(now, 10*time.Minute)
			said = err.Error()
		} else {
			c.retry = paseo.CheckRetry{}
		}
		if said != c.said && said != "" && ctx.Err() == nil {
			p.logf("pause %s: %s", x.Agent, said)
		}
		c.said = said
	}
	for agent := range checks {
		if !seen[agent] {
			delete(checks, agent)
		}
	}
}

// check ends x when its time has come and says what it did or waits for.
func (p *pauser) check(ctx context.Context, x pause.Pause, c *pauseCheck, now time.Time) (string, error) {
	home := p.eng.ResolveHome(x.Home)
	record, err := p.eng.Stored(x.Agent, home)
	if err != nil {
		if !agentGone(home, x.Agent) {
			return "", err
		}
		return p.drop(x, pause.EndGone)
	}
	if archived, _ := record.String("archivedAt"); archived != "" {
		return p.drop(x, pause.EndGone)
	}
	// A person's message only: a child's finish notice is not recorded as
	// one, so an agent that got just that is still resumed.
	if paseo.ParseTime(record.Value("lastUserMessageAt")) > seconds(x.At) {
		return p.drop(x, pause.EndWoken)
	}
	if x.Until.Clear {
		if said, clear, err := p.clear(ctx, x, home, record); err != nil || !clear {
			return said, err
		}
	}
	due, err := p.due(ctx, x, home, record, now)
	if err != nil {
		return "", err
	}
	if !due {
		return "", p.stopAgain(ctx, x, c, home, record)
	}
	if c.due.IsZero() {
		c.due = now
	}
	if x.Until.Window != "" {
		room, err := p.eng.Room(ctx, home, record)
		if err != nil && now.Sub(c.due) < pauseBlindWait {
			return "", fmt.Errorf("its %s limit has reset, but its quota cannot be read: %w", x.Until.Window, err)
		}
		if err == nil && !room {
			return "its " + x.Until.Window + " limit has reset; waiting until its account is usable", nil
		}
	}
	live, err := p.cli.Inspect(ctx, x.Agent, home)
	if err != nil {
		return "", err
	}
	if status, _ := live.String("Status"); status == "running" || status == "initializing" {
		return p.drop(x, pause.EndWoken)
	}
	because := "its time has come"
	if x.Until.Window != "" {
		because = "your account's " + x.Until.Window + " limit has reset"
	} else if x.Until.Clear {
		because = "your account has room again"
	}
	if _, err := p.endBecause(ctx, x.Agent, true, because); err != nil {
		return "", err
	}
	return "ended: " + pause.EndResumed, nil
}

// stopAgain interrupts a paused agent that something other than a person
// woke, such as a child's finish notice or a schedule: what woke it is in its
// conversation when it resumes. It acts on the second round in a row that
// finds a turn running, as a person's message may reach the agent's record a
// little after its turn starts.
func (p *pauser) stopAgain(ctx context.Context, x pause.Pause, c *pauseCheck, home string, record *paseo.Object) error {
	if status, _ := record.String("lastStatus"); status != "running" {
		c.ran = 0
		if x.KeepTurn {
			return p.store.Update(x.Agent, func(q *pause.Pause) { q.KeepTurn = false })
		}
		return nil
	}
	if c.ran++; x.KeepTurn || c.ran < 2 {
		return nil
	}
	c.ran = 0
	if err := p.cli.Stop(ctx, x.Agent, home); err != nil {
		return fmt.Errorf("stopping it again: %w", err)
	}
	p.logf("pause %s: something woke it; stopped again", x.Agent)
	if x.Stopped {
		return nil
	}
	return p.store.Update(x.Agent, func(q *pause.Pause) { q.Stopped = true })
}

func (p *pauser) drop(x pause.Pause, how string) (string, error) {
	p.ending.Lock()
	defer p.ending.Unlock()
	if _, err := p.store.End(x.Agent, how); err != nil {
		return "", err
	}
	if p.changed != nil {
		p.changed(x.Agent)
	}
	return "ended: " + how, nil
}

// clear reports whether the account a reserve's pause waits for has room, the
// reserve included, and auto-continue may resume the agent.
func (p *pauser) clear(ctx context.Context, x pause.Pause, home string, record *paseo.Object) (string, bool, error) {
	if !p.reserve.known() {
		return "", false, nil
	}
	room, err := p.eng.Room(ctx, home, record)
	if err != nil {
		return "", false, err
	}
	if !room {
		if x.Waiting {
			err = p.store.Update(x.Agent, func(q *pause.Pause) { q.Waiting = false })
		}
		return "", false, err
	}
	on, err := p.autoContinues(x.Agent, home)
	if err != nil {
		return "", false, err
	}
	if !on {
		const said = "its account has room again; auto-continue is off, so it waits for someone to resume it"
		if x.Waiting {
			return said, false, nil
		}
		return said, false, p.store.Update(x.Agent, func(q *pause.Pause) { q.Waiting = true })
	}
	return "", true, nil
}

// due reports whether what x waits for has happened.
func (p *pauser) due(ctx context.Context, x pause.Pause, home string, record *paseo.Object, now time.Time) (bool, error) {
	switch {
	case x.Until.Clear:
		return true, nil // clear has looked
	case x.Until.At != nil:
		return !now.Before(*x.Until.At), nil
	case x.Until.Window == "":
		return false, nil
	case x.Until.ResetsAt != nil && !now.Before(*x.Until.ResetsAt):
		return true, nil
	}
	account := x.Account
	if account == "" {
		var err error
		if account, err = p.accountOf(home, record); err != nil {
			return false, err
		}
	}
	w, found, err := p.window(ctx, account, x.Until.Window)
	if err != nil {
		return false, err
	}
	if x.Until.ResetBetween(x.At, now, w) {
		return true, nil
	}
	if found && x.Until.ResetsAt == nil && w.ResetsAt != nil {
		return false, p.store.Update(x.Agent, func(q *pause.Pause) {
			q.Account = account
			q.Until.ResetsAt, q.Until.UsedPercent = w.ResetsAt, w.UsedPercent
		})
	}
	return false, nil
}

// window reads the account's usage window of this name ("weekly" or "5h");
// of several, the fullest.
func (p *pauser) window(ctx context.Context, account, name string) (pause.Reading, bool, error) {
	out := pause.Reading{}
	s, err := p.quotas.snap(ctx, account, pauseReadingAge)
	if err != nil {
		return out, false, err
	}
	used := func(w model.Window) float64 {
		if w.UsedPercent == nil {
			return 0
		}
		return *w.UsedPercent
	}
	var best *model.Window
	for i, w := range s.Windows {
		if w.Window == name && w.Scope == model.ScopeAccount && (best == nil || used(w) > used(*best)) {
			best = &s.Windows[i]
		}
	}
	if best == nil {
		return out, false, nil
	}
	out.UsedPercent = best.UsedPercent
	if best.ResetsAt != nil {
		t := time.Unix(int64(*best.ResetsAt), 0)
		out.ResetsAt = &t
	}
	return out, true, nil
}

// accountOf is the account whose quota the agent uses now.
func (p *pauser) accountOf(home string, record *paseo.Object) (string, error) {
	id, err := p.eng.SeatOf(home, record)
	if err != nil {
		return "", err
	}
	switch id.Agent {
	case model.Codex:
		return p.quotas.codexAccount(id.NativeHome)
	case paseo.AgentOpenCode:
		seat, ok := opencode.SeatOf(paseo.ModelOf(record))
		if !ok {
			return "", fmt.Errorf("its OpenCode model names no account")
		}
		return seat, nil
	case paseo.AgentAgy:
		return model.ID(model.Agy, id.Profile), nil
	}
	return model.ID(model.Claude, id.Profile), nil
}

func (p *pauser) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *pauser) logf(format string, args ...any) {
	logger := p.log
	if logger == nil {
		logger = log.Default()
	}
	logger.Printf(format, args...)
}

func seconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// agentGone reports that this Paseo home is readable and has no such agent.
func agentGone(home, agent string) bool {
	agents := filepath.Join(home, "agents")
	if entries, err := os.ReadDir(agents); err != nil || len(entries) == 0 {
		return false
	}
	flat, _ := filepath.Glob(filepath.Join(agents, agent+".json"))
	nested, _ := filepath.Glob(filepath.Join(agents, "*", agent+".json"))
	return len(flat)+len(nested) == 0
}
