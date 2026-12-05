package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

func TestProbeModelOf(t *testing.T) {
	p := Provider{Models: []string{"deepseek-v4.1-flash-1017", "glm-5.4", "qwen4-max", "deepseek-v4.1-flash"}}
	if m := ProbeModelOf(p); m != "deepseek-v4.1-flash" {
		t.Errorf("lightest: %q", m)
	}
	if m := ProbeModelOf(Provider{Models: []string{"qwen4-max", "glm-5.4"}}); m != "glm-5.4" {
		t.Errorf("no light word: %q", m)
	}
	p.ProbeModel = "qwen4-max"
	if m := ProbeModelOf(p); m != "qwen4-max" {
		t.Errorf("configured: %q", m)
	}
}

func TestQuotaRefusal(t *testing.T) {
	quota := `{"error":{"code":"insufficient_quota","message":"Your token-plan quota has been exhausted."}}`
	if !quotaRefusal(429, []byte(quota)) {
		t.Error("insufficient_quota is a quota refusal")
	}
	if quotaRefusal(429, []byte(`{"error":{"message":"Requests rate limit exceeded"}}`)) {
		t.Error("a rate limit is not quota")
	}
	if errorText([]byte(quota)) != "Your token-plan quota has been exhausted." {
		t.Errorf("error text: %q", errorText([]byte(quota)))
	}
}

// TestProbeSchedule walks one quota failure through the probe schedule:
// none before 15 minutes, then a refusal, an unrelated error, and a success
// that unblocks the seat; a new failure starts over.
func TestProbeSchedule(t *testing.T) {
	cfg, _ := setup(t)
	sql := &fakeSQL{turns: fixture(t, "turns.json")}
	r := NewReader(cfg, sql, nil)
	var logged []string
	r.logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }

	type reply struct {
		status int
		body   string
	}
	next := reply{429, `{"error":{"code":"insufficient_quota","message":"Your token-plan quota has been exhausted."}}`}
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer sk-fake-probe" {
			t.Errorf("request %s auth %q", req.URL.Path, req.Header.Get("Authorization"))
		}
		var body map[string]any
		json.NewDecoder(req.Body).Decode(&body)
		requests = append(requests, body)
		w.WriteHeader(next.status)
		w.Write([]byte(next.body))
	}))
	defer srv.Close()
	probeOn := true
	r.discover = func() ([]Provider, error) {
		return []Provider{{ID: "alibaba-model-studio", Label: "Token Plan", Kind: KindTurns, Probe: probeOn,
			BaseURL: srv.URL + "/v1/", Models: []string{"qwen4-max", "deepseek-v4.1-flash"}, apiKey: "sk-fake-probe"}}, nil
	}
	failedAt := time.Unix(1796475000, 0)
	var prev *model.Snapshot
	read := func(after time.Duration) model.Snapshot {
		now := failedAt.Add(after)
		s, err := r.Read(context.Background(), ref("alibaba-model-studio"),
			model.ReadOptions{Now: func() time.Time { return now }, Previous: prev})
		if err != nil {
			t.Fatal(err)
		}
		prev = &s
		return s
	}
	native := func(s model.Snapshot) Native {
		var n Native
		json.Unmarshal(s.Native, &n)
		return n
	}

	if s := read(10 * time.Minute); s.Verdict != model.Blocked || len(requests) != 0 {
		t.Fatalf("before 15 minutes: %s, %d requests", s.Verdict, len(requests))
	}
	s := read(16 * time.Minute)
	if s.Verdict != model.Blocked || len(requests) != 1 || native(s).Probe.Outcome != ProbeQuota {
		t.Fatalf("first probe: %s, %d requests, %+v", s.Verdict, len(requests), native(s).Probe)
	}
	b := requests[0]
	if b["model"] != "deepseek-v4.1-flash" || b["max_tokens"] != float64(1) || b["tools"] != nil || b["system"] != nil ||
		len(b["messages"].([]any)) != 1 {
		t.Errorf("not minimal: %v", b)
	}
	if read(40 * time.Minute); len(requests) != 1 {
		t.Errorf("second probe before 30 minutes after the first: %d", len(requests))
	}
	next = reply{500, `{"error":{"message":"internal error"}}`}
	s = read(47 * time.Minute)
	if s.Verdict != model.Blocked || len(requests) != 2 || native(s).Probe.Outcome != ProbeError || len(logged) != 1 ||
		strings.Contains(logged[0], "sk-fake") {
		t.Fatalf("an error is not recovery and is logged: %s, %+v, %q", s.Verdict, native(s).Probe, logged)
	}
	if read(46*time.Minute + time.Hour); len(requests) != 2 {
		t.Error("third probe before an hour")
	}
	next = reply{200, `{"choices":[{"message":{"content":"h"}}]}`}
	s = read(48*time.Minute + time.Hour)
	if s.Verdict != model.Usable || len(requests) != 3 {
		t.Fatalf("a successful probe unblocks: %s, %d requests", s.Verdict, len(requests))
	}
	if s = read(3 * time.Hour); s.Verdict != model.Usable || len(requests) != 3 {
		t.Errorf("stays usable without probing again: %s, %d", s.Verdict, len(requests))
	}

	// A new failure (another turn id) starts its own schedule.
	n := native(*prev)
	n.Probe.Failure = "evt_older"
	prev.Native, _ = json.Marshal(n)
	// Three hours after it, the first probe is due at once.
	if s = read(3 * time.Hour); native(s).Probe.Count != 1 || native(s).Probe.Failure == "evt_older" || len(requests) != 4 {
		t.Errorf("new failure: %s %+v, %d requests", s.Verdict, native(s).Probe, len(requests))
	}

	// Probing off: no request, ever.
	probeOn = false
	prev = nil
	before := len(requests)
	if s = read(5 * time.Hour); s.Verdict != model.Blocked || len(requests) != before {
		t.Errorf("probe off: %s, %d requests", s.Verdict, len(requests)-before)
	}
}
