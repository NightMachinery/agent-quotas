// Package launchd installs the daemon as a per-user launchd agent.
package launchd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// Label is the launchd job label.
const Label = "io.github.nightmachinery.agent-quotas"

// backgroundLabel is the label of the job that runs while nobody is logged
// in. It must differ from Label: launchd does not load a login's job when the
// background domain already has one of the same label.
const backgroundLabel = Label + ".background"

// jobs are the places a daemon's job can be. Before December 2026 the
// background job had the login's label.
func jobs() []string {
	return []string{guiDomain() + "/" + Label, userDomain() + "/" + backgroundLabel, userDomain() + "/" + Label}
}

// Spec is what goes into the plist.
type Spec struct {
	Label   string
	Binary  string
	LogPath string
	Path    string
	Home    string
	// Background makes a job for launchd's background user domain, which is
	// there while nobody is logged in at the screen.
	Background bool
}

var plist = template.Must(template.New("plist").Funcs(template.FuncMap{"x": xmlEscape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{x .Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{x .Binary}}</string>
		<string>serve</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
{{- if .Background}}
	<key>LimitLoadToSessionType</key>
	<string>Background</string>
{{- end}}
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>WorkingDirectory</key>
	<string>{{x .Home}}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>{{x .Path}}</string>
	</dict>
	<key>StandardOutPath</key>
	<string>{{x .LogPath}}</string>
	<key>StandardErrorPath</key>
	<string>{{x .LogPath}}</string>
</dict>
</plist>
`))

func xmlEscape(s string) string {
	var b bytes.Buffer
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Render returns the plist for spec.
func Render(spec Spec) (string, error) {
	var b bytes.Buffer
	err := plist.Execute(&b, spec)
	return b.String(), err
}

// Tools are the programs the daemon runs; their directories go on its PATH.
var Tools = []string{"codex", "agy", "paseo", "tmux", "kitty", "hs", "agent_session", "claude", "security", "osascript"}

// SearchPath builds the daemon's PATH: the directories of the tools found on
// the installing shell's PATH, then the usual system directories.
func SearchPath(binary string, lookPath func(string) (string, error), home string) string {
	var dirs []string
	add := func(d string) {
		if d == "" {
			return
		}
		for _, e := range dirs {
			if e == d {
				return
			}
		}
		dirs = append(dirs, d)
	}
	add(filepath.Dir(binary))
	found := map[string]bool{}
	for _, t := range Tools {
		if p, err := lookPath(t); err == nil {
			found[filepath.Dir(p)] = true
		}
	}
	extra := make([]string, 0, len(found))
	for d := range found {
		extra = append(extra, d)
	}
	sort.Strings(extra)
	for _, d := range extra {
		add(d)
	}
	for _, d := range []string{filepath.Join(home, "go", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(d)
	}
	return strings.Join(dirs, ":")
}

// PlistPath is where the agent's plist lives.
func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// backgroundPlist is the job that runs until the next login, next to the log:
// in ~/Library/LaunchAgents launchd would load it by itself.
func backgroundPlist(spec Spec) string {
	return filepath.Join(filepath.Dir(spec.LogPath), "background.plist")
}

func guiDomain() string  { return fmt.Sprintf("gui/%d", os.Getuid()) }
func userDomain() string { return fmt.Sprintf("user/%d", os.Getuid()) }

// noLogin reports that launchd has no GUI domain: nobody is logged in at the
// screen, as after a crash of the window server.
func noLogin(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Domain does not support specified action")
}

// TakeOver stops the background job when this process is the job of a login,
// so that one daemon runs. Any other process does nothing.
func TakeOver(ctx context.Context, run procx.Runner, service string) {
	if service != Label {
		return
	}
	res, err := run.Run(ctx, procx.Cmd{Argv: []string{"launchctl", "managername"}, Timeout: 10 * time.Second})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "Aqua" {
		return
	}
	_, _ = run.Run(ctx, procx.Cmd{Argv: []string{"launchctl", "bootout", userDomain() + "/" + backgroundLabel}, Timeout: 20 * time.Second})
}

// Install writes the plist and (re)loads the job. With nobody logged in at
// the screen it runs in the background domain until the next login.
func Install(ctx context.Context, run procx.Runner, spec Spec, home string) (string, error) {
	text, err := Render(spec)
	if err != nil {
		return "", err
	}
	path := PlistPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return "", err
	}
	return path, register(ctx, run, path, func() (string, error) {
		spec.Background, spec.Label = true, backgroundLabel
		load := backgroundPlist(spec)
		text, err := Render(spec)
		if err != nil {
			return "", err
		}
		return load, os.WriteFile(load, []byte(text), 0o600)
	})
}

// Restart runs the installed job anew. It registers the job again instead of
// "launchctl kickstart": launchd keeps the signature of the binary it
// registered, and after an update it refuses to start the new one (exit 78,
// "spawn scheduled") until the job is registered again.
func Restart(ctx context.Context, run procx.Runner, home, stateDir string) error {
	path := PlistPath(home)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return errors.New("not installed; run agent-quotas install")
		}
		return err
	}
	return register(ctx, run, path, func() (string, error) {
		load := backgroundPlist(Spec{LogPath: filepath.Join(stateDir, "daemon.log")})
		if _, err := os.Stat(load); err != nil {
			return "", errors.New("nobody is logged in at the screen; run agent-quotas install")
		}
		return load, nil
	})
}

// register stops the job and loads it from the plist at path. With nobody
// logged in at the screen it loads the plist that background names instead,
// into the background domain.
func register(ctx context.Context, run procx.Runner, path string, background func() (string, error)) error {
	domain, load := guiDomain(), path
	for _, job := range jobs() {
		_, _ = run.Run(ctx, procx.Cmd{Argv: []string{"launchctl", "bootout", job}, Timeout: 20 * time.Second})
	}
	// bootout returns before launchd has let go of the job, and a bootstrap
	// then fails ("Bootstrap failed: 5: Input/output error"), leaving the
	// daemon unloaded. Retry for a while.
	var err error
	for try := 0; try < 6; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(bootstrapRetry):
			}
		}
		if _, err = run.Run(ctx, procx.Cmd{Argv: []string{"launchctl", "bootstrap", domain, load}, Timeout: 20 * time.Second}); err == nil {
			return nil
		}
		if noLogin(err) && domain == guiDomain() {
			bg, bgErr := background()
			if bgErr != nil {
				return bgErr
			}
			domain, load = userDomain(), bg
		}
	}
	return err
}

// bootstrapRetry is the wait between bootstrap attempts (tests shorten it).
var bootstrapRetry = 2 * time.Second

// Uninstall unloads the job and removes the plist.
func Uninstall(ctx context.Context, run procx.Runner, home string) error {
	for _, job := range jobs() {
		_, _ = run.Run(ctx, procx.Cmd{Argv: []string{"launchctl", "bootout", job}, Timeout: 20 * time.Second})
	}
	err := os.Remove(PlistPath(home))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// LookPath is exec.LookPath, exposed for tests.
var LookPath = exec.LookPath
