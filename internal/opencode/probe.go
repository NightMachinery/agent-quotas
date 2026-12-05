package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// A probe asks a blocked "turns" seat one minimal question (a one-word
// prompt, one output token, no tools, no system prompt) to learn whether its
// quota is back, since such a seat has no usage API. Probes run only while
// the seat is blocked by a quota failure: the first 15 minutes after the
// failure, the second 30 minutes after the first, then hourly. The schedule
// lives in the snapshot's native row, so it survives a restart.

// Probe outcomes.
const (
	ProbeOK    = "ok"    // the request succeeded: quota is back
	ProbeQuota = "quota" // refused for quota again
	ProbeError = "error" // anything else: logged, not a recovery
)

// ProbeState is the probing of one quota failure.
type ProbeState struct {
	// Failure is the ID of the failed turn the probes are about; a new
	// failure starts a new schedule.
	Failure string  `json:"failure"`
	Count   int     `json:"count"`
	LastAt  float64 `json:"last_at,omitempty"`
	Outcome string  `json:"outcome,omitempty"`
	Message string  `json:"message,omitempty"`
	Model   string  `json:"model,omitempty"`
}

// probeDelay is the wait before probe number count+1: from the failure for
// the first, from the previous probe after that.
func probeDelay(count int) time.Duration {
	switch count {
	case 0:
		return 15 * time.Minute
	case 1:
		return 30 * time.Minute
	}
	return time.Hour
}

// NextProbe is when the next probe is due.
func (s ProbeState) NextProbe(failedAt float64) time.Time {
	from := failedAt
	if s.Count > 0 {
		from = s.LastAt
	}
	return time.Unix(int64(from), 0).Add(probeDelay(s.Count))
}

// lightWords rank model names from lightest; the probe asks the lightest.
var lightWords = []string{"flash", "lite", "mini", "nano", "turbo", "small", "haiku", "air"}

// ProbeModelOf is the model a probe asks: the configured one, else the
// configured model whose name sounds lightest (then the shortest name).
func ProbeModelOf(p Provider) string {
	if p.ProbeModel != "" {
		return p.ProbeModel
	}
	best, bestRank := "", len(lightWords)+1
	for _, m := range p.Models {
		rank := len(lightWords)
		for i, w := range lightWords {
			if strings.Contains(strings.ToLower(m), w) {
				rank = i
				break
			}
		}
		if best == "" || rank < bestRank || (rank == bestRank && len(m) < len(best)) {
			best, bestRank = m, rank
		}
	}
	return best
}

// probe sends the minimal request and classifies the answer.
func (r *Reader) probe(ctx context.Context, p Provider, modelID string) (outcome, msg string) {
	if p.BaseURL == "" {
		return ProbeError, "no base URL configured for " + p.ID
	}
	if modelID == "" {
		return ProbeError, "no model to probe with: set opencode.providers[].probe_model"
	}
	key, err := p.APIKey(r.cfg)
	if err != nil {
		return ProbeError, err.Error()
	}
	base := strings.TrimRight(p.BaseURL, "/")
	var req *http.Request
	if strings.Contains(p.Package, "anthropic") {
		body, _ := json.Marshal(map[string]any{"model": modelID, "max_tokens": 1,
			"messages": []map[string]string{{"role": "user", "content": "hi"}}})
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/messages", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		}
	} else {
		body, _ := json.Marshal(map[string]any{"model": modelID, "max_tokens": 1, "stream": false,
			"messages": []map[string]string{{"role": "user", "content": "hi"}}})
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	if err != nil {
		return ProbeError, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	client := r.http
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeError, err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 == 2 {
		return ProbeOK, ""
	}
	text := errorText(data)
	if quotaRefusal(resp.StatusCode, data) {
		return ProbeQuota, fmt.Sprintf("%s (HTTP %d)", text, resp.StatusCode)
	}
	return ProbeError, fmt.Sprintf("%s (HTTP %d)", text, resp.StatusCode)
}

// quotaRefusal tells a refusal for exhausted quota from other errors: a
// plain 429 is a rate limit, not quota.
func quotaRefusal(status int, body []byte) bool {
	if status == http.StatusPaymentRequired {
		return true
	}
	b := strings.ToLower(string(body))
	for _, s := range []string{"insufficient_quota", "quota has been exhausted", "exceeded your current quota",
		"allocationquota", "quota exceeded", "insufficient credits"} {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// errorText is the error message of an API error body, or its start.
func errorText(data []byte) string {
	var e struct {
		Error any `json:"error"`
		Msg   any `json:"message"`
	}
	if json.Unmarshal(data, &e) == nil {
		switch v := e.Error.(type) {
		case map[string]any:
			if s, _ := v["message"].(string); s != "" {
				return clipText(s)
			}
		case string:
			return clipText(v)
		}
		if s, _ := e.Msg.(string); s != "" {
			return clipText(s)
		}
	}
	return clipText(strings.TrimSpace(string(data)))
}

func clipText(s string) string {
	if len(s) > 160 {
		return s[:160] + "…"
	}
	return s
}

// probeFailure runs a due probe for a turns seat blocked by the quota
// failure last, and returns the updated state. prev is the state carried
// from the last reading; ran says whether a probe was sent now.
func (r *Reader) probeFailure(ctx context.Context, p Provider, last Turn, prev *ProbeState, now time.Time) (st ProbeState, ran bool) {
	if prev != nil && prev.Failure == last.ID {
		st = *prev
	} else {
		st = ProbeState{Failure: last.ID}
	}
	if !p.Probe || st.Outcome == ProbeOK || now.Before(st.NextProbe(last.At)) {
		return st, false
	}
	// Never more than one probe of a seat in flight.
	lock := r.probeLock(p.ID)
	if !lock.TryLock() {
		return st, false
	}
	defer lock.Unlock()
	modelID := ProbeModelOf(p)
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	outcome, msg := r.probe(pctx, p, modelID)
	st.Count++
	st.LastAt = model.Unix(now)
	st.Outcome, st.Message, st.Model = outcome, msg, modelID
	if outcome == ProbeError && r.logf != nil {
		r.logf("opencode: probe of %s (%s) failed: %s", p.ID, modelID, msg)
	}
	return st, true
}
