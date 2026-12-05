package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// QuotaErrorTypes are OpenCode 2's error types for a turn that failed on a
// plan, credit or budget limit (not a per-minute rate limit, which OpenCode
// retries itself).
var QuotaErrorTypes = map[string]bool{
	"provider.quota":                   true,
	"provider.free-limit":              true,
	"provider.budget-limit":            true,
	"provider.model-budget-limit":      true,
	"provider.go-limit":                true,
	"provider.chatgpt-limit":           true,
	"provider.chatgpt-workspace-limit": true,
}

// Turn is one model call OpenCode recorded (an assistant message).
type Turn struct {
	ID       string  `json:"id"`
	Session  string  `json:"session_id"`
	At       float64 `json:"at"` // Unix seconds
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	// Outcome is "ok", "quota" (failed on a limit), "error" (any other
	// failure, which says nothing about quota) or "open" (no result yet).
	// LastTurn also reports "interrupted": the user stopped the turn.
	Outcome     string  `json:"outcome"`
	ErrorType   string  `json:"error_type,omitempty"`
	Status      int     `json:"status,omitempty"`
	Message     string  `json:"message,omitempty"`
	LimitSource string  `json:"limit_source,omitempty"`
	ResetsAt    float64 `json:"resets_at,omitempty"`
}

// DB reads OpenCode's database with the sqlite3 command-line tool (the
// module uses the standard library only), read-only.
type DB struct {
	Path    string
	Sqlite3 string
	Runner  procx.Runner
	Timeout time.Duration
}

// ErrNoDB is returned when OpenCode has no database here.
var ErrNoDB = errors.New("no OpenCode database")

func (d DB) query(ctx context.Context, sql string) ([]map[string]any, error) {
	if _, err := os.Stat(d.Path); err != nil {
		return nil, fmt.Errorf("%w at %s", ErrNoDB, d.Path)
	}
	bin := d.Sqlite3
	if bin == "" {
		bin = "sqlite3"
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	res, err := d.Runner.Run(ctx, procx.Cmd{
		Argv:    []string{bin, "-readonly", "-json", "-cmd", ".timeout 5000", d.Path, sql},
		Timeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite3: %v: %s", err, strings.TrimSpace(string(res.Stderr)))
	}
	out := strings.TrimSpace(string(res.Stdout))
	if out == "" {
		return nil, nil
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, fmt.Errorf("sqlite3 output: %w", err)
	}
	return rows, nil
}

const turnColumns = `id, session_id, time_created AS t,
  json_extract(data,'$.model.providerID') AS provider,
  json_extract(data,'$.model.id') AS model,
  json_extract(data,'$.time.completed') AS completed,
  json_extract(data,'$.error.type') AS etype,
  json_extract(data,'$.error.status') AS estatus,
  json_extract(data,'$.error.message') AS emsg,
  json_extract(data,'$.error.response.body') AS ebody`

// Recent returns the assistant turns since the given time, newest first
// (at most limit of them).
func (d DB) Recent(ctx context.Context, since time.Time, limit int) ([]Turn, error) {
	sql := fmt.Sprintf(`SELECT %s FROM session_message WHERE type='assistant' AND time_created >= %d
ORDER BY time_created DESC LIMIT %d`, turnColumns, since.UnixMilli(), limit)
	rows, err := d.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	out := make([]Turn, 0, len(rows))
	for _, r := range rows {
		out = append(out, turnOf(r))
	}
	return out, nil
}

// sessionID is the shape of an OpenCode session id; anything else is
// refused before it reaches SQL.
var sessionID = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)

// LastTurn is how a session's latest turn ended: its newest idle record
// (a finished turn) or assistant message, unless a user message is newer
// (a turn after it has started). ok is false when the session has no
// finished turn to judge.
func (d DB) LastTurn(ctx context.Context, session string) (turn Turn, ok bool, err error) {
	if !sessionID.MatchString(session) {
		return Turn{}, false, fmt.Errorf("not an OpenCode session id: %q", session)
	}
	sql := fmt.Sprintf(`SELECT type, json_extract(data,'$.outcome') AS outcome, %s FROM session_message
WHERE session_id = '%s' AND type IN ('idle','user','assistant') ORDER BY seq DESC LIMIT 6`, turnColumns, session)
	rows, err := d.query(ctx, sql)
	if err != nil {
		return Turn{}, false, err
	}
	for _, r := range rows {
		switch str(r["type"]) {
		case "user":
			return Turn{}, false, nil
		case "idle":
			t := turnOf(r)
			switch str(r["outcome"]) {
			case "failed":
				if t.Outcome != "quota" {
					t.Outcome = "error"
				}
			case "succeeded":
				t.Outcome = "ok"
			default:
				t.Outcome = "interrupted"
			}
			if t.ErrorType == "aborted" {
				t.Outcome = "interrupted"
			}
			return t, true, nil
		case "assistant":
			t := turnOf(r)
			if t.Outcome == "open" {
				return Turn{}, false, nil
			}
			if t.ErrorType == "aborted" {
				t.Outcome = "interrupted"
			}
			return t, true, nil
		}
	}
	return Turn{}, false, nil
}

func turnOf(r map[string]any) Turn {
	t := Turn{
		ID: str(r["id"]), Session: str(r["session_id"]), Provider: str(r["provider"]), Model: str(r["model"]),
		ErrorType: str(r["etype"]), Message: str(r["emsg"]),
	}
	if ms, ok := num(r["t"]); ok {
		t.At = ms / 1000
	}
	if s, ok := num(r["estatus"]); ok {
		t.Status = int(s)
	}
	body := str(r["ebody"])
	if body != "" {
		t.LimitSource, t.ResetsAt = bodyHints(body)
	}
	_, completed := num(r["completed"])
	switch {
	case t.ErrorType != "" && (QuotaErrorTypes[t.ErrorType] || strings.Contains(body, "insufficient_quota")):
		t.Outcome = "quota"
	case t.ErrorType != "":
		t.Outcome = "error"
	case completed:
		t.Outcome = "ok"
	default:
		t.Outcome = "open"
	}
	if len(t.Message) > 300 {
		t.Message = t.Message[:300] + "…"
	}
	return t
}

// bodyHints reads OpenRouter-style error metadata: which limit refused
// (limit_source) and when it resets (resets_at).
func bodyHints(body string) (source string, resetsAt float64) {
	var doc struct {
		Error struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &doc) != nil {
		return "", 0
	}
	md := doc.Error.Metadata
	source = str(md["limit_source"])
	if s := str(md["resets_at"]); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			resetsAt = float64(t.Unix())
		}
	}
	return source, resetsAt
}

// Latest is, per provider, the newest turn that says something about quota:
// a success or a quota failure. Other failures and open turns are skipped.
func Latest(turns []Turn) map[string]Turn {
	out := map[string]Turn{}
	for _, t := range turns { // newest first
		if t.Outcome != "ok" && t.Outcome != "quota" {
			continue
		}
		if prev, seen := out[t.Provider]; !seen || t.At > prev.At {
			out[t.Provider] = t
		}
	}
	return out
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(t, 64)
		return f, err == nil
	}
	return 0, false
}
