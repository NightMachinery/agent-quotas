package paseo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
)

// alibabaTimeout is the real message of an OpenCode turn on Alibaba Model
// Studio that failed with HTTP 400 on a temporary download timeout.
const alibabaTimeout = "An error occurred in model serving, error message is: [Temporary multimodal download failure: timeout]"

// Real error texts from Paseo records, Claude and Codex transcripts and
// OpenCode's database (ids removed), plus the classes the brief names.
var transientCases = []struct {
	kind, text string
	want       bool
}{
	// Temporary: real.
	{"", alibabaTimeout, true},
	{"server_overloaded", "Selected model is at capacity. Please try a different model.", true},
	{"other", "workspace routing discovery timed out", true},
	{"server_error", "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)", true},
	{"server_error", "API Error: No response from API (waited 3m, then 10m on the retry). If a proxy or gateway " +
		"on your network holds responses until they complete, raise API_TIMEOUT_MS or " +
		"CLAUDE_STREAM_FIRST_BYTE_TIMEOUT_MS to wait longer.", true},
	{"", "The stream was interrupted. Please try again.", true},
	// Temporary: the other classes.
	{"", "Overloaded", true},
	{"", "API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}", true},
	{"", "API Error: 500 Internal server error", true},
	{"", "502 Bad Gateway", true},
	{"", "Service Unavailable", true},
	{"", "504 Gateway Timeout", true},
	{"", "stream disconnected before completion: error sending request", true},
	{"", "read ECONNRESET", true},
	{"", "socket hang up", true},
	{"", "Request timed out.", true},
	// Never: real.
	{"authentication_failed", "Failed to authenticate: OAuth session expired and could not be refreshed", false},
	{"authentication_failed", "Failed to authenticate. API Error: 403 Attention Required! | Cloudflare", false},
	{"authentication_failed", "Login expired · Please run /login", false},
	{"authentication_failed", "Not logged in · Please run /login", false},
	{"rate_limit", "You've hit your 5-hour limit · resets 9:30pm (Europe/Berlin)", false},
	{"usage_limit_exceeded", "You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase " +
		"more credits or try again at 7:45 AM.", false},
	{"", "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 164h57m35s.", false},
	{"", "This request requires more credits, or fewer max_tokens. You requested up to 131072 tokens, " +
		"but can only afford 89745.", false},
	{"", "This content was flagged for possible cybersecurity risk. If this seems wrong, try rephrasing your request.", false},
	{"", "Step interrupted", false},
	{"", `{"detail":"Bad Request"}`, false},
	{"other", "Guardian needs compaction; restart from the parent checkpoint", false},
	{"", "Claude stopped unexpectedly (exit code 143). Any background shells, monitors or other work it had " +
		"running were terminated with it.", false},
	{"", "Claude Code returned an error result: No conversation found with session ID: x", false},
	{"", "Network connection failed", false},
	// Never: the other classes.
	{"", "prompt is too long: 212000 tokens > 200000 maximum", false},
	{"", "This model's maximum context length is 128000 tokens", false},
	{"", "Invalid parameter: temperature must be at most 1", false},
	{"", "Image format not supported", false},
	{"", "Request interrupted by user", false},
	{"", "Request timed out: invalid API key", false},
	{"", "", false},
}

func TestTransientClassification(t *testing.T) {
	for _, c := range transientCases {
		if got := Transient(c.kind, c.text); got != c.want {
			t.Errorf("Transient(%q, %q) = %v, want %v", c.kind, c.text, got, c.want)
		}
	}
}

func TestShortError(t *testing.T) {
	if got := shortError("Request timed out.\nmore"); got != "Request timed out" {
		t.Error(got)
	}
	if got := []rune(shortError(strings.Repeat("x", 400))); len(got) != 160 {
		t.Error(len(got))
	}
}

// transientHarness is a registered agent whose last turn failed with the
// Alibaba timeout in lastError, on a clock the test moves.
func transientHarness(t *testing.T) (*harness, *time.Time) {
	h := newHarness(t)
	clock := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	h.e.Now = func() time.Time { return clock }
	h.record.Set("lastError", alibabaTimeout)
	h.record.Set("lastUserMessageAt", clock.Add(-10*time.Minute).Format(time.RFC3339Nano))
	h.record.Set("lastActivityAt", clock.Format(time.RFC3339Nano))
	h.record.Set("provider", h.provider)
	h.record.Set("cwd", "/tmp/project")
	return h, &clock
}

// failAgain makes the agent's turn fail again, started at the given time.
func failAgain(h *harness, started time.Time, n int) {
	h.record.Set("lastUserMessageAt", started.Format(time.RFC3339Nano))
	h.record.Set("lastActivityAt", started.Format(time.RFC3339Nano))
	h.record.Set("attentionTimestamp", "error-again-"+string(rune('a'+n)))
}

func TestTransientResumeBacksOffAndStopsAfterThree(t *testing.T) {
	h, clock := transientHarness(t)
	if s := h.tick(); s != StatusTransientWaiting {
		t.Fatal(s)
	}
	if len(h.paseo.sent) != 0 {
		t.Fatal("sent before the backoff")
	}
	if wake := epochOf(h.read().Value("wake_at")); wake != float64(clock.Add(time.Minute).Unix()) {
		t.Fatalf("wake_at %v", wake)
	}
	for i, wait := range TransientBackoff {
		*clock = clock.Add(wait - time.Second)
		if s := h.tick(); s != StatusTransientWaiting {
			t.Fatalf("resume %d early: %s", i+1, s)
		}
		*clock = clock.Add(time.Second)
		if s := h.tick(); s != StatusTransientSent {
			t.Fatalf("resume %d: %s", i+1, s)
		}
		if len(h.paseo.sent) != i+1 {
			t.Fatalf("resume %d: %d sends", i+1, len(h.paseo.sent))
		}
		// The resumed turn fails the same way.
		*clock = clock.Add(5 * time.Second)
		failAgain(h, *clock, i)
	}
	want := "Continue. (The last turn failed on a temporary provider error: " +
		"An error occurred in model serving, error message is: [Temporary multimodal download failure: timeout].)"
	if h.paseo.sent[0].text != want {
		t.Fatalf("text %q", h.paseo.sent[0].text)
	}
	if s := h.tick(); s != StatusTransientGaveUp {
		t.Fatal(s)
	}
	*clock = clock.Add(time.Hour)
	h.tick()
	if len(h.paseo.sent) != TransientCap {
		t.Fatal(len(h.paseo.sent))
	}
}

func TestTransientSameFailureWaitsForNextStepAfterSend(t *testing.T) {
	h, clock := transientHarness(t)
	h.tick()
	*clock = clock.Add(time.Minute)
	h.tick()
	// The resumed turn has not started yet: the old failure is still shown.
	*clock = clock.Add(2 * time.Minute)
	if s := h.tick(); s != StatusTransientWaiting {
		t.Fatal(s)
	}
	if len(h.paseo.sent) != 1 {
		t.Fatal(len(h.paseo.sent))
	}
}

func TestTransientNewTurnStartsNewCount(t *testing.T) {
	h, clock := transientHarness(t)
	h.tick()
	*clock = clock.Add(time.Minute)
	h.tick() // resume 1
	// The user starts a new turn an hour later, and it fails too.
	*clock = clock.Add(time.Hour)
	failAgain(h, *clock, 0)
	h.tick()
	tr, _ := h.read().Object("transient")
	if n, _ := numberOf(tr.Value("resumes")); n != 0 {
		t.Fatalf("resumes %d", n)
	}
	if next := epochOf(tr.Value("next_at")); next != float64(clock.Add(time.Minute).Unix()) {
		t.Fatalf("next_at %v", next)
	}
}

func TestTransientCountSurvivesRestartAndSettles(t *testing.T) {
	h, clock := transientHarness(t)
	h.tick()
	*clock = clock.Add(time.Minute)
	h.tick() // resume 1
	// A new engine (a daemon restart) reads the count from the file.
	h.e = &Engine{Config: h.e.Config, Paseo: h.paseo, Quotas: h.quotas, UserHome: h.user,
		Getenv: h.e.Getenv, Now: h.e.Now, storedFn: h.e.storedFn}
	*clock = clock.Add(5 * time.Second)
	failAgain(h, *clock, 0)
	h.tick()
	tr, _ := h.read().Object("transient")
	if n, _ := numberOf(tr.Value("resumes")); n != 1 {
		t.Fatalf("resumes %d", n)
	}
	// The next turn goes through: the count is cleared.
	h.snapshot.Set("Status", "idle")
	h.record.Set("lastStatus", "idle")
	h.record.Set("lastError", nil)
	h.e.transcriptFn = func(*Object, Identity) (string, error) { return "", nil }
	h.tick()
	if _, ok := h.read().Object("transient"); ok {
		t.Fatal("count kept after a good turn")
	}
}

func TestTransientNeverForAuthErrors(t *testing.T) {
	h, clock := transientHarness(t)
	h.record.Set("lastError", "Failed to authenticate: OAuth session expired and could not be refreshed")
	for i := 0; i < 4; i++ {
		*clock = clock.Add(20 * time.Minute)
		if s := h.tick(); s != StatusWaitingNew {
			t.Fatal(s)
		}
	}
	if len(h.paseo.sent) != 0 {
		t.Fatal("sent")
	}
}

func TestTransientConfigSwitchAndConsent(t *testing.T) {
	h, clock := transientHarness(t)
	off := false
	h.e.Config.Paseo.TransientResumes = &off
	h.tick()
	*clock = clock.Add(time.Hour)
	if s := h.tick(); s != StatusWaitingNew {
		t.Fatal(s)
	}
	h.e.Config.Paseo.TransientResumes = nil
	h.state.Set("enabled", false)
	h.write()
	if s := h.tick(); s != StatusOff {
		t.Fatal(s)
	}
	if len(h.paseo.sent) != 0 {
		t.Fatal("sent")
	}
}

func TestTransientOldFailureIsLeft(t *testing.T) {
	h, clock := transientHarness(t)
	h.record.Set("lastActivityAt", clock.Add(-7*time.Hour).Format(time.RFC3339Nano))
	if s := h.tick(); s != StatusTransientStale {
		t.Fatal(s)
	}
	*clock = clock.Add(time.Hour)
	h.tick()
	if len(h.paseo.sent) != 0 {
		t.Fatal("sent")
	}
}

func TestTransientPollScreensUntilDue(t *testing.T) {
	h, clock := transientHarness(t)
	ctx := context.Background()
	if s, err := h.e.Poll(ctx, h.path, &PollListing{}); err != nil || s != StatusTransientWaiting {
		t.Fatal(s, err)
	}
	inspects := 0
	h.paseo.snapshots = nil
	counting := &countingPaseo{fakePaseo: h.paseo, n: &inspects}
	h.e.Paseo = counting
	*clock = clock.Add(30 * time.Second)
	if s, _ := h.e.Poll(ctx, h.path, &PollListing{}); s != StatusTransientWaiting || inspects != 0 {
		t.Fatalf("%s, %d inspects", s, inspects)
	}
	*clock = clock.Add(30 * time.Second)
	if s, _ := h.e.Poll(ctx, h.path, &PollListing{}); s != StatusTransientSent {
		t.Fatal(s)
	}
}

type countingPaseo struct {
	*fakePaseo
	n *int
}

func (c *countingPaseo) Inspect(ctx context.Context, agentID, home string) (*Object, error) {
	*c.n++
	return c.fakePaseo.Inspect(ctx, agentID, home)
}

func TestTransientListing(t *testing.T) {
	h, _ := transientHarness(t)
	h.path = filepath.Join(h.e.StateDir(), "x-agent-id.json")
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write()
	h.tick()
	regs, err := h.e.Registrations()
	if err != nil || len(regs) != 1 || regs[0].Transient == nil {
		t.Fatalf("%+v %v", regs, err)
	}
	tr := regs[0].Transient
	if tr.Resumes != 0 || tr.Cap != 3 || tr.NextAt == 0 || tr.Stopped || !strings.Contains(tr.Message, "Temporary") {
		t.Fatalf("%+v", tr)
	}
}

func TestTransientFromClaudeTranscript(t *testing.T) {
	f := newClaudeFixture(t)
	binding := Obj("agent", "claude", "native_home", f.native)
	entry := limitEntry("err-1")
	entry.Set("error", "server_error")
	entry.Set("message", Obj("content", []any{Obj("type", "text",
		"text", "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)")}))
	f.write(userEntry("go"), entry)
	if got, msg, err := f.e.transientFailure("idle", f.record, binding, f.home); err != nil || got == "" ||
		!strings.Contains(msg, "ENOTFOUND") {
		t.Fatalf("%q %q %v", got, msg, err)
	}
	if f.failure() != "" {
		t.Fatal("a server error is a quota failure")
	}
	entry.Set("error", "authentication_failed")
	entry.Set("message", Obj("content", []any{Obj("type", "text", "text", "Login expired · Please run /login")}))
	f.write(userEntry("go"), entry)
	if got, _, _ := f.e.transientFailure("idle", f.record, binding, f.home); got != "" {
		t.Fatal("an auth error is transient")
	}
	f.write(userEntry("go"), limitEntry("limit-1"))
	if got, _, _ := f.e.transientFailure("idle", f.record, binding, f.home); got != "" {
		t.Fatal("a limit is transient")
	}
}

func TestTransientFromCodexLog(t *testing.T) {
	f := newCodexFixture(t)
	e := &Engine{}
	binding := Obj("agent", "codex", "native_home", f.native)
	overload := event("task_complete", "t1", "", "Selected model is at capacity. Please try a different model.")
	overload.Value("payload").(*Object).Value("error").(*Object).Set("codex_error_info", "server_overloaded")
	writeJSONL(t, f.log, event("task_started", "t1", "", ""), overload)
	if got, _, err := e.transientFailure("idle", f.record, binding, ""); err != nil || got == "" {
		t.Fatalf("%q %v", got, err)
	}
	if f.failure(t) != "" {
		t.Fatal("an overload is a quota failure")
	}
	writeJSONL(t, f.log, event("task_started", "t1", "", ""),
		event("task_complete", "t1", "", "You’ve hit your usage limit. Visit https://example.test/usage"))
	if got, _, _ := e.transientFailure("idle", f.record, binding, ""); got != "" {
		t.Fatal("a usage limit is transient")
	}
}

func TestTransientFromOpenCode(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "ocdata")
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "opencode.db"), nil, 0o600)
	e := &Engine{UserHome: root, Config: &config.Config{OpenCode: config.OpenCode{DataDir: data}}}
	record := Obj("id", "a1", "provider", "opencode", "lastStatus", "idle",
		"persistence", Obj("provider", "opencode", "sessionId", "ses_abc123"))
	binding := Obj("agent", AgentOpenCode, "native_home", data)
	e.openCodeRunner = sqlRunner{`[{"type":"idle","outcome":"failed","id":"evt_1","session_id":"ses_abc123",
"etype":"provider.invalid-request","estatus":400,"emsg":"` + alibabaTimeout + `"}]`}
	got, msg, err := e.transientFailure("idle", record, binding, "")
	if err != nil || got == "" || msg != shortError(alibabaTimeout) {
		t.Fatalf("%q %q %v", got, msg, err)
	}
	if f, _ := e.failureOf(Obj("Status", "idle"), record, binding, ""); f != "" {
		t.Fatal("a temporary failure is a quota failure")
	}
	e.openCodeRunner = sqlRunner{`[{"type":"idle","outcome":"interrupted","id":"evt_2","session_id":"ses_abc123",
"etype":"aborted","emsg":"Request timed out"}]`}
	if got, _, _ := e.transientFailure("idle", record, binding, ""); got != "" {
		t.Fatal("an interrupted turn is transient")
	}
	e.openCodeRunner = sqlRunner{`[{"type":"idle","outcome":"failed","id":"evt_3","session_id":"ses_abc123",
"etype":"provider.auth","estatus":401,"emsg":"Invalid API key"}]`}
	if got, _, _ := e.transientFailure("idle", record, binding, ""); got != "" {
		t.Fatal("an auth failure is transient")
	}
}
