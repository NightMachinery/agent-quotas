package codex

// Priming. A Codex usage window (5h, weekly) starts its clock at the
// account's first request once the previous window has ended. Until then
// every read reports it at 0% with its reset a full window after the read,
// so an idle account's reset keeps sliding later. The daemon sends such an
// account one tiny request: the clock starts now, and the reset comes as
// early as it can. Priming never delays a reset; it costs one small request.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

const (
	// unstartedSlack: a window whose reset is within this of a full window
	// after the read has not started (reads and the server's clock differ
	// by seconds).
	unstartedSlack = 3 * time.Minute
	// primeCooldown: the next prime of an account waits this long, so the
	// reads just after a prime (which may still show it unstarted) do not
	// prime again; primeFailCooldown after a failed prime.
	primeCooldown     = 30 * time.Minute
	primeFailCooldown = 2 * time.Hour
	primeTimeout      = 2 * time.Minute
	primePrompt       = "Reply with OK and nothing else."
)

// PrimeRecord is one line of the prime log (PrimeLog).
type PrimeRecord struct {
	At      float64 `json:"at"`
	Account string  `json:"account"`
	// Windows are the unstarted windows the request started ("5h", "weekly").
	Windows           []string `json:"windows"`
	Model             string   `json:"model"`
	OK                bool     `json:"ok"`
	InputTokens       int64    `json:"input_tokens"`
	CachedInputTokens int64    `json:"cached_input_tokens"`
	OutputTokens      int64    `json:"output_tokens"`
	Error             string   `json:"error,omitempty"`
	// Saved names the logins a token refresh during the request was saved to.
	Saved []string `json:"saved,omitempty"`
}

// PrimeLogPath is the prime log in a state directory.
func PrimeLogPath(stateDir string) string { return filepath.Join(stateDir, "codex-primes.jsonl") }

// unstartedWindows names the account-wide Codex windows of a usable snapshot
// that have not started, as far as mode ("all", "weekly") covers them.
func unstartedWindows(s model.Snapshot, mode string, now time.Time) []string {
	if s.Verdict != model.Usable || (mode != "all" && mode != "weekly") {
		return nil
	}
	var out []string
	for _, w := range s.Windows {
		if w.Scope != "account" || !strings.HasPrefix(w.Key, "codex-") ||
			w.UsedPercent == nil || w.ResetsAt == nil || w.WindowMinutes == nil {
			continue
		}
		if *w.UsedPercent != 0 || (mode == "weekly" && *w.WindowMinutes != 10080) {
			continue
		}
		full := time.Duration(*w.WindowMinutes * float64(time.Minute))
		reset := time.Unix(int64(*w.ResetsAt), 0)
		if reset.Sub(now) >= full-unstartedSlack {
			out = append(out, w.Window)
		}
	}
	return out
}

// maybePrime primes the account of a fresh snapshot when a window has not
// started and the account is not cooling down, and logs the attempt.
func (r *Reader) maybePrime(ctx context.Context, ref model.AccountRef, snap model.Snapshot, now time.Time) {
	if !r.Prime || r.cfg == nil {
		return
	}
	windows := unstartedWindows(snap, r.cfg.Codex.Prime, now)
	if len(windows) == 0 {
		return
	}
	r.primeMu.Lock()
	if r.primeNext == nil {
		r.primeNext = map[string]time.Time{}
	}
	if now.Before(r.primeNext[ref.ID]) {
		r.primeMu.Unlock()
		return
	}
	r.primeNext[ref.ID] = now.Add(primeCooldown)
	r.primeMu.Unlock()

	rec := r.prime(ctx, ref, windows)
	rec.At = float64(now.UnixNano()) / 1e9
	if !rec.OK {
		r.primeMu.Lock()
		r.primeNext[ref.ID] = now.Add(primeFailCooldown)
		r.primeMu.Unlock()
	}
	if r.PrimeLog != "" {
		if err := appendJSONL(r.PrimeLog, rec); err != nil && r.Logf != nil {
			r.Logf("codex prime log: %v", err)
		}
	}
	if r.Logf != nil {
		if rec.OK {
			r.Logf("codex prime %s: started %s (%d input, %d output tokens)", ref.ID, strings.Join(windows, ", "), rec.InputTokens, rec.OutputTokens)
		} else {
			r.Logf("codex prime %s: failed: %s", ref.ID, rec.Error)
		}
	}
}

// prime sends the account one tiny request from an isolated CODEX_HOME that
// holds only its login: no config, so no MCP servers or hooks start.
func (r *Reader) prime(ctx context.Context, ref model.AccountRef, windows []string) PrimeRecord {
	rec := PrimeRecord{Account: ref.ID, Windows: windows, Model: r.cfg.Codex.PrimeModel}
	fail := func(err error) PrimeRecord {
		rec.Error = err.Error()
		return rec
	}
	authFile, codexHome := ref.Extra[ExtraAuthFile], ref.Extra[ExtraCodexHome]
	if authFile == "" || codexHome == "" {
		return fail(fmt.Errorf("no auth file for %s", ref.ID))
	}
	before, ok := fileBytes(authFile)
	if !ok {
		return fail(fmt.Errorf("auth file missing"))
	}
	tmp, err := os.MkdirTemp("", "codex-prime-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, "auth.json"), before, 0o600); err != nil {
		return fail(err)
	}
	argv := []string{r.argv()[0], "exec", "--skip-git-repo-check", "--ephemeral", "--json",
		"-s", "read-only", "-m", rec.Model, "-c", "model_reasoning_effort=low", "-C", tmp, primePrompt}
	res, runErr := r.run.Run(ctx, procx.Cmd{Argv: argv, Env: r.env(tmp), Dir: tmp, Stdin: []byte{}, Timeout: primeTimeout})

	// Save a token refresh first, whatever the request's outcome.
	if after, ok := fileBytes(filepath.Join(tmp, "auth.json")); ok {
		saved, err := saveRefreshed(before, after, authFile, filepath.Join(codexHome, "auth.json"))
		for _, p := range saved {
			rec.Saved = append(rec.Saved, homeRelative(p, r.home()))
		}
		if err != nil {
			return fail(fmt.Errorf("saving the refreshed login: %w", err))
		}
	}
	completed := false
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		var ev struct {
			Type  string `json:"type"`
			Usage *struct {
				InputTokens       int64 `json:"input_tokens"`
				CachedInputTokens int64 `json:"cached_input_tokens"`
				OutputTokens      int64 `json:"output_tokens"`
			} `json:"usage"`
			Error   *struct{ Message string } `json:"error"`
			Message string                    `json:"message"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "turn.completed":
			completed = true
			if ev.Usage != nil {
				rec.InputTokens, rec.CachedInputTokens, rec.OutputTokens = ev.Usage.InputTokens, ev.Usage.CachedInputTokens, ev.Usage.OutputTokens
			}
		case "turn.failed", "error":
			if ev.Error != nil && ev.Error.Message != "" {
				rec.Error = ev.Error.Message
			} else if ev.Message != "" {
				rec.Error = ev.Message
			}
		}
	}
	if completed && runErr == nil {
		rec.OK = true
		rec.Error = ""
		return rec
	}
	if rec.Error == "" {
		if runErr != nil {
			rec.Error = runErr.Error()
		} else {
			rec.Error = "codex exec ended without completing the turn"
		}
	}
	rec.Error = truncate(rec.Error, 300)
	return rec
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func appendJSONL(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// PrimeSummary is what the prime log adds up to since a time: how many
// primes, and their tokens, split by what they were for. A prime of the 5h
// window alone is the cost of priming 5h windows; one that started a weekly
// window would have been sent with weekly priming alone.
func PrimeSummary(path string, since time.Time) (string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "No primes logged (" + path + ").\n", nil
	}
	if err != nil {
		return "", err
	}
	type tally struct {
		n, failed     int
		input, output int64
		first, last   float64
	}
	kinds := map[string]*tally{}
	order := []string{"5h only", "weekly (and 5h)"}
	var first, last float64
	for _, line := range strings.Split(string(data), "\n") {
		var rec PrimeRecord
		if json.Unmarshal([]byte(line), &rec) != nil || rec.At < float64(since.Unix()) {
			continue
		}
		kind := "5h only"
		for _, w := range rec.Windows {
			if w == "weekly" {
				kind = "weekly (and 5h)"
			}
		}
		t := kinds[kind]
		if t == nil {
			t = &tally{}
			kinds[kind] = t
		}
		t.n++
		if !rec.OK {
			t.failed++
		}
		t.input += rec.InputTokens
		t.output += rec.OutputTokens
		if first == 0 || rec.At < first {
			first = rec.At
		}
		last = max(last, rec.At)
	}
	if first == 0 {
		return "No primes since " + since.Format("2006-01-02 15:04") + ".\n", nil
	}
	days := max((last-first)/86400, 1)
	var b strings.Builder
	fmt.Fprintf(&b, "Codex primes %s to %s (%.1f days):\n",
		time.Unix(int64(first), 0).Format("2006-01-02 15:04"), time.Unix(int64(last), 0).Format("2006-01-02 15:04"), days)
	for _, k := range order {
		t := kinds[k]
		if t == nil {
			continue
		}
		fmt.Fprintf(&b, "  %-16s %4d primes (%d failed), %d input + %d output tokens, %.0f input tokens/day\n",
			k, t.n, t.failed, t.input, t.output, float64(t.input)/days)
	}
	return b.String(), nil
}
