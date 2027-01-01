package launchd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

func TestRenderPlist(t *testing.T) {
	text, err := Render(Spec{Label: Label, Binary: "/opt/x/agent-quotas", LogPath: "/tmp/s/daemon.log",
		Path: "/opt/x:/usr/bin", Home: "/home/u&v"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<string>serve</string>", "<key>KeepAlive</key>\n\t<true/>",
		"<key>RunAtLoad</key>\n\t<true/>", "/home/u&amp;v", "<string>/opt/x:/usr/bin</string>", Label} {
		if !strings.Contains(text, want) {
			t.Errorf("plist lacks %q:\n%s", want, text)
		}
	}
}

func TestSearchPath(t *testing.T) {
	look := func(name string) (string, error) {
		switch name {
		case "codex":
			return "/opt/homebrew/bin/codex", nil
		case "paseo":
			return "/home/u/.local/bin/paseo", nil
		}
		return "", errors.New("absent")
	}
	got := SearchPath("/home/u/go/bin/agent-quotas", look, "/home/u")
	want := "/home/u/go/bin:/home/u/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if got != want {
		t.Fatalf("PATH\n got %s\nwant %s", got, want)
	}
}

type fakeRun struct {
	argvs [][]string
	// failBootstraps is how many bootstraps fail before one succeeds.
	failBootstraps int
	// noGUI refuses the GUI domain, as with nobody logged in at the screen.
	noGUI bool
	// manager is what "launchctl managername" prints.
	manager string
}

func (f *fakeRun) Run(_ context.Context, c procx.Cmd) (procx.Result, error) {
	f.argvs = append(f.argvs, c.Argv)
	if c.Argv[1] == "managername" {
		return procx.Result{Stdout: []byte(f.manager + "\n")}, nil
	}
	if f.noGUI && c.Argv[1] == "bootstrap" && strings.HasPrefix(c.Argv[2], "gui/") {
		return procx.Result{ExitCode: 125}, errors.New("launchctl: exit status 125: Bootstrap failed: 125: Domain does not support specified action")
	}
	if len(c.Argv) > 1 && c.Argv[1] == "bootstrap" && f.failBootstraps > 0 {
		f.failBootstraps--
		return procx.Result{ExitCode: 5}, errors.New("Bootstrap failed: 5: Input/output error")
	}
	return procx.Result{}, nil
}

// A bootstrap right after bootout can fail while launchd still holds the job.
func TestInstallRetriesBootstrap(t *testing.T) {
	defer func(d time.Duration) { bootstrapRetry = d }(bootstrapRetry)
	bootstrapRetry = time.Millisecond
	home := t.TempDir()
	run := &fakeRun{failBootstraps: 2}
	if _, err := Install(context.Background(), run, Spec{Label: Label, Binary: "/b", LogPath: "/l", Path: "/p", Home: home}, home); err != nil {
		t.Fatal(err)
	}
	if len(run.argvs) != 6 {
		t.Errorf("launchctl calls %v", run.argvs)
	}
	run = &fakeRun{failBootstraps: 99}
	if _, err := Install(context.Background(), run, Spec{Label: Label, Binary: "/b", LogPath: "/l", Path: "/p", Home: home}, home); err == nil {
		t.Error("a bootstrap that never works is not an error")
	}
}

func TestInstallUninstallWithFakeLaunchctl(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	path, err := Install(context.Background(), run, Spec{Label: Label, Binary: "/b", LogPath: "/l", Path: "/p", Home: home}, home)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(home, "Library", "LaunchAgents", Label+".plist") {
		t.Fatalf("path %s", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if len(run.argvs) != 4 || run.argvs[3][1] != "bootstrap" {
		t.Fatalf("launchctl calls %v", run.argvs)
	}
	if err := Uninstall(context.Background(), run, home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("plist not removed")
	}
}

// A restart registers the installed job again, as launchd refuses an updated
// binary under the old registration, and leaves its plist alone.
func TestRestartRegistersAgain(t *testing.T) {
	defer func(d time.Duration) { bootstrapRetry = d }(bootstrapRetry)
	bootstrapRetry = time.Millisecond
	home := t.TempDir()
	run := &fakeRun{failBootstraps: 1}
	if err := Restart(context.Background(), run, home, home); err == nil || len(run.argvs) != 0 {
		t.Fatalf("a restart of a job that is not installed: %v, calls %v", err, run.argvs)
	}
	path := PlistPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Restart(context.Background(), run, home, home); err != nil {
		t.Fatal(err)
	}
	last := run.argvs[len(run.argvs)-1]
	if run.argvs[0][1] != "bootout" || last[1] != "bootstrap" || last[2] != guiDomain() || last[3] != path {
		t.Errorf("launchctl calls %v", run.argvs)
	}
	if text, _ := os.ReadFile(path); string(text) != "mine" {
		t.Errorf("the plist changed: %s", text)
	}

	// Nobody logged in: the background job where install made one, else an
	// error that says what to do.
	run = &fakeRun{noGUI: true}
	if err := Restart(context.Background(), run, home, home); err == nil || !strings.Contains(err.Error(), "agent-quotas install") {
		t.Errorf("without a background job: %v", err)
	}
	bg := filepath.Join(home, "background.plist")
	if err := os.WriteFile(bg, []byte("bg"), 0o600); err != nil {
		t.Fatal(err)
	}
	run = &fakeRun{noGUI: true}
	if err := Restart(context.Background(), run, home, home); err != nil {
		t.Fatal(err)
	}
	if last := run.argvs[len(run.argvs)-1]; last[2] != userDomain() || last[3] != bg {
		t.Errorf("launchctl calls %v", run.argvs)
	}
}

// With nobody logged in at the screen the job runs in the background domain;
// the plist of the next login is there all the same.
func TestInstallWithoutALogin(t *testing.T) {
	defer func(d time.Duration) { bootstrapRetry = d }(bootstrapRetry)
	bootstrapRetry = time.Millisecond
	home := t.TempDir()
	run := &fakeRun{noGUI: true}
	spec := Spec{Label: Label, Binary: "/b", LogPath: filepath.Join(home, "daemon.log"), Path: "/p", Home: home}
	path, err := Install(context.Background(), run, spec, home)
	if err != nil {
		t.Fatal(err)
	}
	last := run.argvs[len(run.argvs)-1]
	if last[1] != "bootstrap" || !strings.HasPrefix(last[2], "user/") {
		t.Fatalf("launchctl calls %v", run.argvs)
	}
	job, err := os.ReadFile(last[3])
	if err != nil || !strings.Contains(string(job), "<string>Background</string>") {
		t.Errorf("the background job: %v\n%s", err, job)
	}
	// launchd refuses a login's job whose label the background domain has.
	if !strings.Contains(string(job), "<string>"+backgroundLabel+"</string>") || backgroundLabel == Label {
		t.Errorf("the background job has the login's label:\n%s", job)
	}
	login, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(login), "Background") {
		t.Errorf("the login job: %v\n%s", err, login)
	}
}

func TestTakeOver(t *testing.T) {
	for _, c := range []struct {
		service, manager string
		stops            bool
	}{{Label, "Aqua", true}, {Label, "Background", false}, {"", "Aqua", false}} {
		run := &fakeRun{manager: c.manager}
		TakeOver(context.Background(), run, c.service)
		stops := false
		for _, a := range run.argvs {
			stops = stops || a[1] == "bootout" && strings.HasPrefix(a[2], "user/") && strings.HasSuffix(a[2], "/"+backgroundLabel)
		}
		if stops != c.stops {
			t.Errorf("%+v: launchctl calls %v", c, run.argvs)
		}
	}
}
