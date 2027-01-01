package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/paseo"
	"github.com/NightMachinery/agent-quotas/internal/pause"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

const pausedAgent = "11111111-1111-4111-8111-111111111111"

// pauseRig is a Paseo home with one agent, its quota and a fake paseo command.
type pauseRig struct {
	t       *testing.T
	home    string
	now     time.Time
	status  string
	sendErr error
	sent    []string
	weekly  model.Window
	verdict bool // the account has room
	readErr error
	stopErr error
	stops   int
	reloads int
	fresh   int // accounts read again
	log     bytes.Buffer
	// provider is the agent's, "" for claude.
	provider string
	checks   map[string]*pauseCheck
	*pauser
}

func (r *pauseRig) Run(_ context.Context, c procx.Cmd) (procx.Result, error) {
	line := strings.Join(c.Argv, " ")
	switch {
	case strings.Contains(line, " inspect "):
		return procx.Result{Stdout: []byte(fmt.Sprintf(`{"Id":%q,"Status":%q,"Title":"T"}`, pausedAgent, r.status))}, nil
	case strings.Contains(line, " send "):
		r.sent = append(r.sent, line)
		return procx.Result{Stdout: []byte("{}")}, r.sendErr
	case strings.Contains(line, " agent stop "):
		r.stops++
		return procx.Result{}, r.stopErr
	case strings.Contains(line, " agent reload "):
		r.reloads++
		return procx.Result{}, nil
	}
	return procx.Result{}, errors.New("unexpected command: " + line)
}

func (r *pauseRig) agent(fields string) {
	r.t.Helper()
	dir := filepath.Join(r.home, "agents", "project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	provider := r.provider
	if provider == "" {
		provider = "claude"
	}
	body := fmt.Sprintf(`{"id":%q,"provider":%q,"lastStatus":"idle","config":{"model":"claude-opus-5-6"}%s}`, pausedAgent, provider, fields)
	if err := os.WriteFile(filepath.Join(dir, pausedAgent+".json"), []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pauseRig) set(used float64, resets time.Time) {
	at := float64(resets.Unix())
	r.weekly = model.Window{Key: "weekly_all", Window: "weekly", Scope: model.ScopeAccount, UsedPercent: &used, ResetsAt: &at, Blocking: true}
	r.verdict = used < 100
}

func (r *pauseRig) after(d time.Duration) *pauseRig {
	r.now = r.now.Add(d)
	r.round(context.Background(), r.checks)
	return r
}

func (r *pauseRig) how() string {
	paused, ended := r.store.List()
	if len(paused) == 1 && len(ended) == 0 {
		return "paused"
	}
	if len(paused) == 0 && len(ended) == 1 {
		return ended[0].How
	}
	return fmt.Sprintf("%d paused, %d ended", len(paused), len(ended))
}

func newPauseRig(t *testing.T) *pauseRig {
	root := t.TempDir()
	r := &pauseRig{t: t, home: filepath.Join(root, "paseo"), now: time.Date(2026, 12, 31, 18, 50, 0, 0, time.UTC), status: "idle", checks: map[string]*pauseCheck{}}
	r.agent("")
	r.set(96, r.now.Add(19*time.Hour))
	store, err := pause.Open(filepath.Join(root, "pauses.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.Now = func() time.Time { return r.now }
	cfg := &config.Config{}
	quotas := quotaAdapter{cfg: cfg, maxAge: time.Minute, snap: func(_ context.Context, id string, _ time.Duration) (model.Snapshot, error) {
		if r.readErr != nil {
			return model.Snapshot{}, r.readErr
		}
		s := model.Snapshot{ID: id, Source: "test", Verdict: model.Usable, Windows: []model.Window{r.weekly}}
		if !r.verdict {
			s.Verdict = model.Blocked
		}
		return s, nil
	}}
	eng := paseo.New(cfg, quotas)
	eng.UserHome = root
	r.pauser = &pauser{cfg: cfg, store: store, eng: eng, cli: paseo.CLI{Runner: r}, quotas: quotas,
		log: log.New(&r.log, "", 0), now: func() time.Time { return r.now }}
	return r
}

func (r *pauseRig) pause(until pause.Until) pause.Pause {
	r.t.Helper()
	x, err := r.start(context.Background(), PauseRequest{NoStop: true, Pause: pause.Pause{Agent: pausedAgent, Home: r.home, At: r.now, Until: until}})
	if err != nil {
		r.t.Fatal(err)
	}
	return x
}

func TestPauseEndsAtTheWeeklyReset(t *testing.T) {
	r := newPauseRig(t)
	x := r.pause(pause.Until{Window: "weekly"})
	if x.Account == "" || x.Until.ResetsAt == nil || !x.Until.ResetsAt.Equal(r.now.Add(19*time.Hour)) {
		t.Fatalf("the pause does not know its reset: %+v", x)
	}
	r.set(100, r.now.Add(19*time.Hour))
	if r.after(18*time.Hour + 59*time.Minute); r.how() != "paused" || len(r.sent) != 0 {
		t.Fatal(r.how(), r.sent)
	}
	// The reset has come, but the account still reads as full.
	if r.after(time.Minute); r.how() != "paused" || len(r.sent) != 0 {
		t.Fatal(r.how(), r.sent)
	}
	r.set(1, r.now.Add(7*24*time.Hour))
	if r.after(time.Minute); r.how() != pause.EndResumed || len(r.sent) != 1 || !strings.Contains(r.sent[0], "weekly limit has reset") {
		t.Fatal(r.how(), r.sent, r.log.String())
	}
	if r.after(time.Minute); len(r.sent) != 1 {
		t.Fatal("resumed twice")
	}
}

// Pauses made before the reset time was kept.
func TestPauseWithoutAResetTimeEndsToo(t *testing.T) {
	for _, late := range []bool{false, true} {
		r := newPauseRig(t)
		if err := r.store.Put(pause.Pause{Agent: pausedAgent, Home: r.home, Why: pause.WhyUser, At: r.now, Until: pause.Until{Window: "weekly"}}); err != nil {
			t.Fatal(err)
		}
		if !late {
			r.after(time.Hour)
			if x, ok := r.store.Get(pausedAgent); !ok || x.Until.ResetsAt == nil {
				t.Fatalf("its reset was not looked up: %+v", x)
			}
		}
		r.set(3, r.now.Add(7*24*time.Hour+18*time.Hour))
		if r.after(21 * time.Hour); r.how() != pause.EndResumed || len(r.sent) != 1 {
			t.Fatal(late, r.how(), r.sent, r.log.String())
		}
	}
}

func TestPauseEndsAtATime(t *testing.T) {
	r := newPauseRig(t)
	at := r.now.Add(2 * time.Hour)
	r.pause(pause.Until{At: &at})
	if r.after(time.Hour); r.how() != "paused" {
		t.Fatal(r.how())
	}
	if r.after(time.Hour); r.how() != pause.EndResumed || len(r.sent) != 1 {
		t.Fatal(r.how(), r.sent)
	}
}

// A new end for a paused agent leaves since when it is paused.
func TestPauseAgainKeepsItsStart(t *testing.T) {
	r := newPauseRig(t)
	first := r.pause(pause.Until{Window: "weekly"})
	r.now = r.now.Add(time.Hour)
	at := r.now.Add(2 * time.Hour)
	if x := r.pause(pause.Until{At: &at}); !x.At.Equal(first.At) || x.Until.Window != "" || !x.Until.At.Equal(at) {
		t.Fatalf("%+v", x)
	}
}

func TestPauseEndsWithoutAPrompt(t *testing.T) {
	r := newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.agent(`,"lastUserMessageAt":"2026-12-31T18:49:00Z"`)
	if r.after(time.Minute); r.how() != "paused" {
		t.Fatal("the message before the pause ended it")
	}
	r.agent(`,"lastUserMessageAt":"2026-12-31T18:55:00Z"`)
	if r.after(5 * time.Minute); r.how() != pause.EndWoken || len(r.sent) != 0 {
		t.Fatal(r.how(), r.sent)
	}

	r = newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.agent(`,"archivedAt":"2026-12-31T19:00:00Z"`)
	if r.after(time.Minute); r.how() != pause.EndGone {
		t.Fatal(r.how())
	}

	// Its turn ran on past the reset, so there is nothing to resume.
	r = newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.status = "running"
	r.set(1, r.now.Add(8*24*time.Hour))
	if r.after(20 * time.Hour); r.how() != pause.EndWoken || len(r.sent) != 0 {
		t.Fatal(r.how(), r.sent)
	}
}

func TestPauseWithUnreadableQuota(t *testing.T) {
	r := newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.readErr = errors.New("no answer")
	if r.after(19 * time.Hour); r.how() != "paused" {
		t.Fatal(r.how())
	}
	if r.after(16 * time.Minute); r.how() != pause.EndResumed || len(r.sent) != 1 {
		t.Fatal(r.how(), r.sent, r.log.String())
	}
}

func TestPauseKeepsWaitingWhenTheSendFails(t *testing.T) {
	r := newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.set(1, r.now.Add(8*24*time.Hour))
	r.sendErr = errors.New("host is down")
	if r.after(20 * time.Hour); r.how() != "paused" || len(r.sent) != 1 {
		t.Fatal(r.how(), r.sent)
	}
	// It had arrived after all: the agent's record shows the message.
	r.agent(`,"lastUserMessageAt":"` + r.now.Add(time.Second).Format(time.RFC3339) + `"`)
	if r.after(10 * time.Minute); r.how() != pause.EndWoken || len(r.sent) != 1 {
		t.Fatal(r.how(), r.sent)
	}
}

func TestPauseNeedsAWindowTheAccountHas(t *testing.T) {
	r := newPauseRig(t)
	_, err := r.start(context.Background(), PauseRequest{Pause: pause.Pause{Agent: pausedAgent, Home: r.home, Until: pause.Until{Window: "5h"}}})
	if err == nil || !strings.Contains(err.Error(), "no 5h window") || r.store.Paused(pausedAgent) {
		t.Fatal(err)
	}
}

// A child's finish notice or a schedule is not a person: the pause goes on,
// and the turn it started is stopped.
func TestPauseStopsATurnNobodyAskedFor(t *testing.T) {
	r := newPauseRig(t)
	r.pause(pause.Until{Window: "weekly"})
	r.runs(true)
	if r.after(time.Minute); r.stops != 0 {
		t.Fatal("stopped at once: a person's message may still show up")
	}
	if r.after(time.Minute); r.stops != 1 || r.how() != "paused" {
		t.Fatal(r.stops, r.how())
	}
	r.runs(false)
	r.after(time.Minute)
	// A person's message shows up in time.
	r.runs(true)
	r.after(time.Minute)
	r.agent(`,"lastStatus":"running","lastUserMessageAt":"` + r.now.Format(time.RFC3339) + `"`)
	if r.after(time.Minute); r.stops != 1 || r.how() != pause.EndWoken {
		t.Fatal(r.stops, r.how())
	}
}

func TestPauseLetsAKeptTurnFinish(t *testing.T) {
	r := newPauseRig(t)
	r.runs(true)
	if x := r.pause(pause.Until{Window: "weekly"}); !x.KeepTurn { // no_stop
		t.Fatalf("%+v", x)
	}
	if r.after(time.Minute).after(time.Minute).after(time.Minute); r.stops != 0 {
		t.Fatal("stopped the turn it was to leave running")
	}
	r.runs(false)
	r.after(time.Minute)
	r.runs(true)
	if r.after(time.Minute).after(time.Minute); r.stops != 1 {
		t.Fatal(r.stops)
	}
}
