package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/claude"
	"github.com/NightMachinery/agent-quotas/internal/codex"
	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/render"
)

// colorFlag resolves an auto|always|never colour knob for stdout.
func colorFlag(mode string) bool {
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	switch mode {
	case "always", "y", "on":
		return true
	case "never", "n", "off":
		return false
	}
	return stdoutIsTerminal()
}

func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// trueColor resolves an on|off|auto true-colour knob as the old tools did:
// kitty first, then COLORTERM.
func trueColor(mode string) bool {
	switch mode {
	case "on", "y", "always":
		return true
	case "off", "n", "never":
		return false
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" || strings.Contains(os.Getenv("TERM"), "kitty") {
		return true
	}
	ct := strings.ToLower(os.Getenv("COLORTERM"))
	return ct == "truecolor" || ct == "24bit"
}

func terminalColumns(def int) int {
	var n int
	if _, err := fmt.Sscan(os.Getenv("COLUMNS"), &n); err == nil && n > 0 {
		return n
	}
	return def
}

// providerSnapshots reads every account of one provider (or the named
// accounts) from the daemon or directly.
func providerSnapshots(ctx context.Context, provider string, selectors []string, refresh, direct bool) ([]model.Snapshot, int) {
	if len(selectors) == 0 {
		selectors = []string{provider}
	}
	doc, code := readDocument(ctx, selectors, refresh, direct)
	if code != exitOK {
		return nil, code
	}
	return doc.Accounts, exitOK
}

func natives(snaps []model.Snapshot) []json.RawMessage {
	var rows []json.RawMessage
	for _, s := range snaps {
		if len(s.Native) > 0 {
			rows = append(rows, s.Native)
		}
	}
	return rows
}

// ---- codex-status ----

func cmdCodexStatus(ctx context.Context, args []string) int {
	fs := newFlags("codex-status")
	rf := addReadFlags(fs)
	all := fs.Bool("all", true, "every auth snapshot (--all=false: the active one only)")
	noAll := fs.Bool("no-all", false, "only the active auth")
	fullPct := fs.Float64("full-pct", 0, "utilization at which a window counts as spent (default: config)")
	colorMode := fs.String("color", "auto", "auto|always|never")
	tc := fs.String("true-color", "auto", "on|off|auto")
	darkMode := fs.String("dark-mode", "on", "on|off (light themes when off)")
	darkTheme := fs.String("dark-theme", "", "neon|ember|ocean")
	lightTheme := fs.String("light-theme", "", "day|paper|mint")
	if _, err := parseInterspersed(fs, args); err != nil {
		return exitUsage
	}
	if *noAll {
		*all = false
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-quotas: config: %v\n", err)
		return exitFail
	}
	pct := *fullPct
	if pct == 0 {
		pct = cfg.Codex.FullPct
	}
	snaps, code := providerSnapshots(ctx, model.Codex, nil, *rf.refresh || deus(), *rf.direct)
	if code != exitOK {
		return code
	}
	// The default home only, as codex-status reads ~/.codex.
	var chosen []model.Snapshot
	for _, s := range snaps {
		if !strings.Contains(s.Name, "/") {
			chosen = append(chosen, s)
		}
	}
	if !*all {
		var active []model.Snapshot
		for _, s := range chosen {
			if s.Active != nil && *s.Active {
				active = append(active, s)
			}
		}
		if len(active) == 0 && len(chosen) > 0 {
			active = chosen[:1]
		}
		chosen = active
	}
	rows := natives(chosen)
	if len(rows) == 0 {
		fmt.Fprintln(os.Stderr, "codex-status: no Codex auth found")
		return exitFail
	}
	failed := false
	for _, r := range rows {
		var ok struct {
			OK *bool `json:"ok"`
		}
		if json.Unmarshal(r, &ok) == nil && ok.OK != nil && !*ok.OK {
			failed = true
		}
	}
	if *rf.json {
		data, err := codex.LegacyDocument(rows, *all, time.Now(), pct)
		if err != nil {
			fmt.Fprintf(os.Stderr, "codex-status: %v\n", err)
			return exitFail
		}
		os.Stdout.Write(data)
		if !bytes.HasSuffix(data, []byte("\n")) {
			fmt.Println()
		}
	} else {
		home := codexDefaultHome(cfg)
		opts := codex.RenderOptions{Color: colorFlag(*colorMode), All: *all, FullPct: pct,
			ActivePath: filepath.Join(home, "auth.json"), Now: time.Now(),
			DarkTheme: *darkTheme, LightTheme: *lightTheme, Light: *darkMode == "off"}
		opts.TrueColor = opts.Color && trueColor(*tc)
		if err := codex.RenderHuman(os.Stdout, rows, opts); err != nil {
			fmt.Fprintf(os.Stderr, "codex-status: %v\n", err)
			return exitFail
		}
	}
	if failed {
		return exitFail
	}
	return exitOK
}

func codexDefaultHome(cfg *config.Config) string {
	for _, h := range cfg.Codex.Homes {
		if h.Name == "default" {
			return config.Expand(h.CodexHome)
		}
	}
	return config.Expand("~/.codex")
}

var _ = flag.ErrHelp

// ---- claude-code-usage ----

func cmdClaudeCodeUsage(ctx context.Context, args []string) int {
	fs := newFlags("claude-code-usage")
	rf := addReadFlags(fs)
	all := fs.Bool("all", false, "every configured profile")
	label := fs.String("profile-label", os.Getenv("claude_code_usage_profile"), "the profile to report (default: default)")
	var profiles multiFlag
	fs.Var(&profiles, "profile", "NAME or NAME=CONFIG_DIR (repeatable; the config dir is ignored, the daemon's config decides)")
	configDir := fs.String("config-dir", "", "select the profile whose config dir this is")
	cloud := fs.Bool("cloud-credit", false, "print only each profile's cloud credit line")
	colorMode := fs.String("color", "auto", "auto|always|never")
	tc := fs.String("true-color", "auto", "on|off|auto")
	darkMode := fs.String("dark-mode", "on", "on|off")
	_ = fs.Bool("no-relogin", true, "accepted for compatibility; the daemon never relogs in")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return exitUsage
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-quotas: config: %v\n", err)
		return exitFail
	}
	var names []string
	for _, p := range append([]string(profiles), pos...) {
		name, _, _ := strings.Cut(p, "=")
		names = append(names, name)
	}
	if *configDir != "" {
		want := canonical(*configDir)
		for _, p := range cfg.Claude.Profiles {
			if p.ConfigDir != "" && canonical(p.ConfigDir) == want {
				names = append(names, p.Name)
			}
		}
		if len(names) == 0 {
			fmt.Fprintf(os.Stderr, "claude-code-usage: no configured profile has config dir %s\n", *configDir)
			return exitFail
		}
	}
	if len(names) == 0 && !*all {
		n := *label
		if n == "" {
			n = "default"
		}
		names = []string{n}
	}
	var selectors []string
	for _, n := range names {
		selectors = append(selectors, model.ID(model.Claude, n))
	}
	refresh := *rf.refresh || deus()
	snaps, code := providerSnapshots(ctx, model.Claude, selectors, refresh, *rf.direct)
	if code != exitOK {
		return code
	}
	var rows []json.RawMessage
	for _, s := range snaps {
		rows = append(rows, claude.LegacyRow(s, !refresh && !*rf.direct))
	}
	multi := *all || len(rows) > 1
	if *rf.json {
		os.Stdout.Write(claude.LegacyJSON(rows, multi))
		return claude.LegacyExitCode(rows)
	}
	opts := claude.RenderOptions{Color: colorFlag(*colorMode), Width: terminalColumns(100), Now: time.Now(), Light: *darkMode == "off"}
	opts.TrueColor = opts.Color && trueColor(*tc)
	render := claude.RenderHuman
	if *cloud {
		render = claude.RenderCloudCredit
	}
	if err := render(os.Stdout, rows, opts); err != nil {
		fmt.Fprintf(os.Stderr, "claude-code-usage: %v\n", err)
		return exitFail
	}
	return claude.LegacyExitCode(rows)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// ---- agent-status ----

// providerEnvelope builds one provider's section the way the old collector
// (h-agent-status-collect) did: that provider's legacy --json output.
func providerEnvelope(cfg *config.Config, agent string, snaps []model.Snapshot, fromCache bool, now time.Time) render.Envelope {
	env := render.Envelope{Agent: agent}
	var mine []model.Snapshot
	for _, s := range snaps {
		if s.Provider == agent {
			mine = append(mine, s)
		}
	}
	switch agent {
	case model.Claude:
		var rows []json.RawMessage
		for _, s := range mine {
			rows = append(rows, claude.LegacyRow(s, fromCache))
		}
		if len(rows) > 0 {
			env.Report = claude.LegacyJSON(rows, true)
			env.Exit = claude.LegacyExitCode(rows)
		} else {
			env.Exit = 1
		}
	case model.Codex:
		var rows []json.RawMessage
		for _, s := range mine {
			if !strings.Contains(s.Name, "/") && len(s.Native) > 0 {
				rows = append(rows, s.Native)
				if s.Stale && s.StaleReason != nil && s.FetchedAt != nil && len(s.Windows) > 0 {
					if env.Stale == nil {
						env.Stale = map[string]render.StaleReading{}
					}
					env.Stale[s.Name] = render.StaleReading{FetchedAt: *s.FetchedAt, Reason: *s.StaleReason}
				}
			}
		}
		if len(rows) > 0 {
			if data, err := codex.LegacyDocument(rows, true, now, cfg.Codex.FullPct); err == nil {
				env.Report = data
			} else {
				env.Exit = 1
			}
		} else {
			env.Exit = 1
		}
	case model.Agy:
		env.Report, env.CacheFiles, env.Exit = agyEnvelope(cfg, mine)
	case model.OpenCode, model.OpenAI:
		rows := natives(mine)
		if len(rows) > 0 {
			env.Report, _ = json.Marshal(rows)
		} else {
			env.Exit = 1
		}
	default:
		env.Exit = 2
	}
	return env
}

// hasOpenAI reports whether the OpenAI API account is there and was read:
// just after its key is connected there is nothing to draw yet.
func hasOpenAI(ctx context.Context, cfg *config.Config, direct bool) bool {
	if direct {
		refs, err := openAIReader(cfg).Accounts(ctx)
		return err == nil && len(refs) > 0
	}
	doc, err := newClient(5*time.Second).Accounts(ctx, []string{model.OpenAI}, false)
	return err == nil && len(natives(doc.Accounts)) > 0
}

func cmdAgentStatus(ctx context.Context, args []string) int {
	fs := newFlags("agent-status")
	rf := addReadFlags(fs)
	colorMode := fs.String("color", os.Getenv("agent_status_color"), "auto|always|never")
	absolute := fs.String("absolute", os.Getenv("agent_status_absolute_p"), "auto|y|n")
	columns := fs.Int("columns", 0, "terminal width (default: $agent_status_columns, $COLUMNS, 80)")
	rows := fs.Int("rows", 0, "terminal height, so the radial report leaves a line for the next prompt (default: $agent_status_rows, $LINES; 0: unknown)")
	style := fs.String("style", os.Getenv("agent_status_style"), "radial (a dial per account, the default) or bars (a line per window)")
	graphics := fs.String("graphics", os.Getenv("agent_status_graphics"), "auto|yes|no: radial dials as kitty images (kitty, Ghostty, or tmux in one with allow-passthrough on); auto when stdout is a terminal, yes when it reaches one through a pipe")
	agents, err := parseInterspersed(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(agents) == 0 {
		agents = strings.Fields(os.Getenv("agent_status_agents"))
	}
	if len(agents) == 0 {
		agents = []string{model.Claude, model.Codex, model.Agy, model.OpenCode, model.OpenAI}
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-quotas: config: %v\n", err)
		return exitFail
	}
	// OpenAI's account exists only once a key is connected; until its first
	// reading its section is left out, named or not.
	if slices.Contains(agents, model.OpenAI) && !hasOpenAI(ctx, cfg, *rf.direct) {
		agents = slices.DeleteFunc(slices.Clone(agents), func(a string) bool { return a == model.OpenAI })
	}
	var selectors []string
	for _, a := range agents {
		if a == model.Claude || a == model.Codex || a == model.Agy || a == model.OpenCode || a == model.OpenAI {
			selectors = append(selectors, a)
		}
	}
	refresh := *rf.refresh || deus()
	var snaps []model.Snapshot
	if len(selectors) > 0 {
		doc, code := readDocument(ctx, selectors, refresh, *rf.direct)
		if code != exitOK {
			return code
		}
		snaps = doc.Accounts
	}
	now := time.Now()
	var envs []render.Envelope
	for _, a := range agents {
		envs = append(envs, providerEnvelope(cfg, a, snaps, !refresh && !*rf.direct, now))
	}
	if *rf.json {
		data, err := render.AgentStatusJSON(envs, now)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-status: %v\n", err)
			return exitFail
		}
		os.Stdout.Write(data)
		return exitOK
	}
	cols := *columns
	if cols <= 0 {
		if _, err := fmt.Sscan(os.Getenv("agent_status_columns"), &cols); err != nil || cols <= 0 {
			cols = terminalColumns(80)
		}
	}
	lines := *rows
	if lines <= 0 {
		for _, name := range []string{"agent_status_rows", "LINES"} {
			if _, err := fmt.Sscan(os.Getenv(name), &lines); err == nil && lines > 0 {
				break
			}
			lines = 0
		}
	}
	mode := *colorMode
	if mode == "" {
		mode = "auto"
	}
	abs := *absolute
	if abs == "" {
		abs = "auto"
	}
	st := *style
	switch st {
	case "":
		st = "radial"
	case "radial", "bars":
	default:
		fmt.Fprintf(os.Stderr, "agent-status: --style is radial or bars, not %q\n", st)
		return exitUsage
	}
	gfx := render.GraphicsNone
	switch *graphics {
	case "", "auto":
		if st == "radial" && stdoutIsTerminal() {
			gfx = render.DetectGraphics()
		}
	case "yes":
		if st == "radial" {
			gfx = render.DetectGraphics()
		}
	case "no":
	default:
		fmt.Fprintf(os.Stderr, "agent-status: --graphics is auto, yes or no, not %q\n", *graphics)
		return exitUsage
	}
	opts := render.Options{Columns: cols, Rows: lines, Color: render.AgentStatusColor(mode, stdoutIsTerminal()), Absolute: abs, Now: now, Style: st, Graphics: gfx}
	if err := render.RenderAgentStatus(os.Stdout, envs, opts); err != nil {
		fmt.Fprintf(os.Stderr, "agent-status: %v\n", err)
		return exitFail
	}
	return exitOK
}
