package main

// Paused agents (internal/pause): the socket API and the CLI. Pausing
// interrupts a running turn and records the pause; while it lasts, the
// keeper and auto-continue leave the agent alone. Ending it with resume
// sends the resume prompt agent-desk renders (config paseo.desk_command),
// or `Continue.` without one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/paseo"
	"github.com/NightMachinery/agent-quotas/internal/pause"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// pausesPath is the store's file.
func pausesPath() string { return filepath.Join(config.StateDir(), "pauses.json") }

// PauseRequest is the body of POST /v1/pauses.
type PauseRequest struct {
	pause.Pause
	// NoStop leaves a running turn running (the pause still blocks the
	// keeper and auto-continue).
	NoStop bool `json:"no_stop,omitempty"`
}

// PausesDocument is the answer of GET /v1/pauses.
type PausesDocument struct {
	SchemaVersion int           `json:"schema_version"`
	Paused        []pause.Pause `json:"paused"`
	Ended         []pause.Ended `json:"ended"`
}

// pauser starts and ends pauses.
type pauser struct {
	cfg   *config.Config
	store *pause.Store
	eng   *paseo.Engine
	cli   paseo.CLI
	run   procx.Runner
	// changed is told an agent whose pause ended, so its auto-continue
	// registration is checked again.
	changed func(agentID string)
}

func (p *pauser) start(ctx context.Context, req PauseRequest) (pause.Pause, error) {
	x := req.Pause
	x.Home = p.eng.ResolveHome(x.Home)
	if x.At.IsZero() {
		x.At = time.Now()
	}
	if x.Why == "" {
		x.Why = pause.WhyUser
	}
	snap, err := p.cli.Inspect(ctx, x.Agent, x.Home)
	if err != nil {
		return x, fmt.Errorf("inspecting %s: %w", x.Agent, err)
	}
	if id, _ := snap.String("Id"); id != "" {
		x.Agent = id // a prefix names the full id
	}
	if x.Title == "" {
		x.Title, _ = snap.String("Title")
	}
	if prev, ok := p.store.Get(x.Agent); ok {
		x.Stopped = prev.Stopped
	}
	// Record first, so nothing resumes it between the stop and the record.
	if err := p.store.Put(x); err != nil {
		return x, err
	}
	if status, _ := snap.String("Status"); status == "running" && !req.NoStop {
		if err := p.cli.Stop(ctx, x.Agent, x.Home); err != nil {
			return x, fmt.Errorf("paused, but interrupting its turn failed: %w", err)
		}
		x.Stopped = true
		if err := p.store.Update(x.Agent, func(q *pause.Pause) { q.Stopped = true }); err != nil {
			return x, err
		}
	}
	return x, nil
}

// end ends agent's pause: with resume, it is sent its resume prompt first.
func (p *pauser) end(ctx context.Context, agent string, resume bool) (pause.Pause, error) {
	x, ok := p.store.Get(agent)
	if !ok {
		return x, pause.ErrNotPaused
	}
	how := pause.EndReleased
	if resume {
		text, err := p.resumeText(ctx, x)
		if err != nil {
			return x, err
		}
		behavior := ""
		if p.cfg != nil {
			behavior = p.cfg.Paseo.SendBehavior
		}
		if err := p.cli.Send(ctx, x.Agent, x.Home, text, paseo.SendBehavior(behavior, os.Getenv)); err != nil {
			return x, fmt.Errorf("sending its resume prompt: %w", err)
		}
		how = pause.EndResumed
	}
	x, err := p.store.End(agent, how)
	if err == nil && p.changed != nil {
		p.changed(agent)
	}
	return x, err
}

// resumeText is what a resumed agent is told: agent-desk's prompt where it
// is configured, else `Continue.`.
func (p *pauser) resumeText(ctx context.Context, x pause.Pause) (string, error) {
	desk := ""
	if p.cfg != nil {
		desk = strings.TrimSpace(p.cfg.Paseo.DeskCommand)
	}
	if desk == "" {
		return "Continue.", nil
	}
	run := p.run
	if run == nil {
		run = procx.Exec{}
	}
	argv := append(strings.Fields(desk), "prompt", "resume", x.Agent, "--why", x.Why, "--since", x.At.UTC().Format(time.RFC3339))
	res, err := run.Run(ctx, procx.Cmd{Argv: argv, Timeout: 30 * time.Second})
	if err != nil {
		return "", fmt.Errorf("%s prompt resume: %w", argv[0], err)
	}
	text := strings.TrimSpace(string(res.Stdout))
	if text == "" {
		return "", fmt.Errorf("%s prompt resume printed nothing", argv[0])
	}
	return text, nil
}

func (p *pauser) handlers(srv *daemon.Server) {
	srv.Handle("GET /v1/pauses", func(w http.ResponseWriter, r *http.Request) {
		paused, ended := p.store.List()
		daemon.WriteJSON(w, http.StatusOK, PausesDocument{SchemaVersion: model.SchemaVersion, Paused: paused, Ended: ended})
	})
	srv.Handle("POST /v1/pauses", func(w http.ResponseWriter, r *http.Request) {
		var req PauseRequest
		if err := daemon.ReadJSON(r, &req); err != nil {
			daemon.WriteError(w, err)
			return
		}
		if req.Agent == "" || !req.Until.Valid() {
			daemon.WriteError(w, daemon.ErrBadRequest)
			return
		}
		x, err := p.start(r.Context(), req)
		if err != nil {
			daemon.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "pause": x})
			return
		}
		daemon.WriteJSON(w, http.StatusOK, x)
	})
	srv.Handle("DELETE /v1/pauses/{id}", func(w http.ResponseWriter, r *http.Request) {
		x, err := p.end(r.Context(), r.PathValue("id"), r.URL.Query().Get("resume") == "1")
		switch {
		case errors.Is(err, pause.ErrNotPaused):
			daemon.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		case err != nil:
			daemon.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		default:
			daemon.WriteJSON(w, http.StatusOK, x)
		}
	})
}

// ---- CLI ----

const pauseUsage = `usage: agent-quotas pause AGENT_ID (--window weekly|5h [--resets-at TIME] | --at TIME) [--home DIR] [--no-stop]
       agent-quotas unpause AGENT_ID [--no-resume]
       agent-quotas pauses [--json]

pause interrupts the agent's running turn and leaves it alone (no
auto-continue, no keepalive pings, no compaction) until its account's
window resets or the time comes; TIME is RFC 3339. unpause ends it now,
sending its resume prompt unless --no-resume. Needs the daemon.`

func cmdPause(ctx context.Context, args []string) int {
	fs := newFlags("pause")
	window := fs.String("window", "", "end at this window's reset: weekly or 5h")
	resetsAt := fs.String("resets-at", "", "with --window: when that window resets now (RFC 3339)")
	at := fs.String("at", "", "end at this time (RFC 3339)")
	home := fs.String("home", "", "Paseo daemon home")
	noStop := fs.Bool("no-stop", false, "leave a running turn running")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, pauseUsage) }
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, pauseUsage)
		return exitUsage
	}
	req := PauseRequest{Pause: pause.Pause{Agent: pos[0], Home: *home, Why: pause.WhyUser, SetBy: "cli"}, NoStop: *noStop}
	parse := func(s string) (*time.Time, error) {
		if s == "" {
			return nil, nil
		}
		t, err := time.Parse(time.RFC3339, s)
		return &t, err
	}
	req.Until.Window = *window
	if req.Until.ResetsAt, err = parse(*resetsAt); err == nil {
		req.Until.At, err = parse(*at)
	}
	if err != nil || !req.Until.Valid() {
		fmt.Fprintln(os.Stderr, pauseUsage)
		return exitUsage
	}
	var out pause.Pause
	if err := newClient(2*time.Minute).Do(ctx, "POST", "/v1/pauses", req, &out); err != nil {
		return clientErr(err)
	}
	fmt.Printf("paused %s%s\n", out.Agent, map[bool]string{true: " (its turn was interrupted)"}[out.Stopped])
	return exitOK
}

func cmdUnpause(ctx context.Context, args []string) int {
	fs := newFlags("unpause")
	noResume := fs.Bool("no-resume", false, "end the pause without sending a resume prompt")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, pauseUsage) }
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, pauseUsage)
		return exitUsage
	}
	path := "/v1/pauses/" + pos[0]
	if !*noResume {
		path += "?resume=1"
	}
	if err := newClient(2*time.Minute).Do(ctx, "DELETE", path, nil, nil); err != nil {
		return clientErr(err)
	}
	if *noResume {
		fmt.Println("unpaused")
	} else {
		fmt.Println("resumed")
	}
	return exitOK
}

func cmdPauses(ctx context.Context, args []string) int {
	fs := newFlags("pauses")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, pauseUsage) }
	if _, err := parseInterspersed(fs, args); err != nil {
		return exitUsage
	}
	var doc PausesDocument
	if err := newClient(time.Minute).Do(ctx, "GET", "/v1/pauses", nil, &doc); err != nil {
		return clientErr(err)
	}
	if *asJSON {
		return printJSON(doc)
	}
	if len(doc.Paused) == 0 {
		fmt.Println("no paused agents")
	}
	for _, x := range doc.Paused {
		until := "until its account is clear"
		switch {
		case x.Until.Window != "":
			until = "until its " + x.Until.Window + " reset"
			if x.Until.ResetsAt != nil {
				until += " (" + x.Until.ResetsAt.Local().Format("Mon 15:04") + ")"
			}
		case x.Until.At != nil:
			until = "until " + x.Until.At.Local().Format("Mon 2 Jan 15:04")
		}
		fmt.Printf("%s\t%s\t%s, %s, since %s\n", x.Agent, x.Title, x.Why, until, x.At.Local().Format("Mon 15:04"))
	}
	return exitOK
}
