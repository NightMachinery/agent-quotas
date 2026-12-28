package main

// Unused limit resets: listing them, entering by hand those a provider does
// not report, and using one. See docs/design.md, "Unused
// resets".

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/claude"
	"github.com/NightMachinery/agent-quotas/internal/codex"
	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/resets"
)

// enteredResets is the store as the daemon sees it: a reading that shows a
// reset was used drops the entry.
type enteredResets struct {
	*resets.Store
	log *log.Logger
}

func (e enteredResets) Seen(prev, cur model.Snapshot) {
	if x, ok := e.Observe(prev, cur); ok {
		e.log.Printf("reset %s of %s was used: its weekly window emptied", x.ID, x.Account)
	}
}

// resetUser spends a saved reset: *codex.Reader and *claude.Reader.
type resetUser interface {
	UseReset(ctx context.Context, ref model.AccountRef, creditID, key string) (string, error)
}

type resetsAPI struct {
	store   *resets.Store
	users   map[string]resetUser // by provider
	resolve func(account string) error
	refresh func(ctx context.Context, account string)
	// accounts is every account's last reading.
	accounts func(ctx context.Context) []model.Snapshot
	logPath  string
	log      *log.Logger

	mu sync.Mutex // one use at a time
	// keys remembers the attempt key of a use that got no answer, by reset
	// id, so that trying again repeats that attempt and starts no new one.
	keys map[string]string
}

// UseResetRequest is the body of POST /v1/resets/use.
type UseResetRequest struct {
	Account string `json:"account"`
	Reset   string `json:"reset"`
	By      string `json:"by,omitempty"` // who asked, for the log
}

// UseResetAnswer says how it went. Used: the limits were reset.
type UseResetAnswer struct {
	Used    bool   `json:"used"`
	Outcome string `json:"outcome"`
	Message string `json:"message"`
}

var resetMessages = map[string]UseResetAnswer{
	codex.ResetDone:     {Used: true, Message: "The reset was used: the limits are back."},
	codex.ResetRedeemed: {Used: true, Message: "The reset had already gone through: the limits are back."},
	codex.ResetNothing:  {Message: "Nothing to reset right now, so the reset was kept."},
	codex.ResetNoCredit: {Message: "Codex says this account has no reset left."},

	claude.ResetAlready:    {Used: true, Message: "The reset had already gone through: the limits are back."},
	claude.ResetNotLimited: {Message: "This reset works only once the account is at a limit, so it was kept."},
	claude.ResetCooldown:   {Message: "Claude allows no other reset so soon after the last one, so it was kept."},
	claude.ResetIneligible: {Message: "Claude does not let this account use the reset now, so it was kept."},
}

func newAttemptKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (a *resetsAPI) use(ctx context.Context, req UseResetRequest) (UseResetAnswer, error) {
	provider, _, _ := strings.Cut(req.Account, ":")
	if req.Reset == "" {
		return UseResetAnswer{}, fmt.Errorf("%w: which reset?", daemon.ErrBadRequest)
	}
	if strings.HasPrefix(req.Reset, resets.EnteredPrefix) {
		return UseResetAnswer{}, fmt.Errorf("%w: that reset was entered by hand, so it can only be used where the provider shows it", daemon.ErrBadRequest)
	}
	user := a.users[provider]
	if user == nil {
		return UseResetAnswer{}, fmt.Errorf("%w: only Codex and Claude resets can be used from here", daemon.ErrBadRequest)
	}
	if err := a.resolve(req.Account); err != nil {
		return UseResetAnswer{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key := a.keys[req.Reset]
	if key == "" {
		key = newAttemptKey()
	}
	// The request must run to its end even if whoever asked went away.
	ctx = context.WithoutCancel(ctx)
	outcome, err := user.UseReset(ctx, model.AccountRef{ID: req.Account, Provider: provider}, req.Reset, key)
	u := resets.Use{At: model.Unix(time.Now()), Account: req.Account, Reset: req.Reset, By: req.By, Outcome: outcome}
	if err != nil {
		u.Error = err.Error()
		a.keys[req.Reset] = key
	} else {
		delete(a.keys, req.Reset)
	}
	a.log.Printf("use reset %s of %s for %q: outcome %q, error %q", u.Reset, u.Account, u.By, u.Outcome, u.Error)
	if lerr := resets.AppendUse(a.logPath, u); lerr != nil {
		a.log.Printf("resets log: %v", lerr)
	}
	a.refresh(ctx, req.Account)
	if err != nil {
		return UseResetAnswer{}, err
	}
	out := resetMessages[outcome]
	out.Outcome = outcome
	return out, nil
}

func resetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, resets.ErrNotFound), errors.Is(err, model.ErrResetUnavailable):
		daemon.WriteJSON(w, http.StatusNotFound, daemon.ErrorBody{Error: err.Error(), Code: "no_such_reset"})
	case errors.Is(err, model.ErrUnknownAccount), errors.Is(err, daemon.ErrBadRequest):
		daemon.WriteError(w, err)
	default:
		daemon.WriteJSON(w, http.StatusBadGateway, daemon.ErrorBody{Error: err.Error(), Code: "reset_failed"})
	}
}

func (a *resetsAPI) handlers(srv *daemon.Server) {
	srv.Handle("GET /v1/resets", func(w http.ResponseWriter, r *http.Request) {
		daemon.WriteJSON(w, http.StatusOK, map[string]any{"schema_version": model.SchemaVersion,
			"entered": a.store.List(), "unused": unusedResets(a.accounts(r.Context()))})
	})
	srv.Handle("POST /v1/resets", func(w http.ResponseWriter, r *http.Request) {
		var req resets.Entry
		if err := daemon.ReadJSON(r, &req); err != nil {
			daemon.WriteError(w, err)
			return
		}
		if err := a.resolve(req.Account); err != nil {
			daemon.WriteError(w, err)
			return
		}
		if req.ExpiresAt == nil || strings.HasPrefix(req.Account, model.Codex+":") {
			daemon.WriteError(w, fmt.Errorf("%w: give an account that does not report its resets (not Codex), and an expiry", daemon.ErrBadRequest))
			return
		}
		e, err := a.store.Add(req.Account, req.Title, *req.ExpiresAt)
		if err != nil {
			daemon.WriteError(w, fmt.Errorf("%w: %v", daemon.ErrBadRequest, err))
			return
		}
		daemon.WriteJSON(w, http.StatusOK, e)
	})
	srv.Handle("DELETE /v1/resets/{id}", func(w http.ResponseWriter, r *http.Request) {
		e, err := a.store.Remove(r.PathValue("id"))
		if err != nil {
			resetError(w, err)
			return
		}
		daemon.WriteJSON(w, http.StatusOK, e)
	})
	srv.Handle("POST /v1/resets/use", func(w http.ResponseWriter, r *http.Request) {
		var req UseResetRequest
		if err := daemon.ReadJSON(r, &req); err != nil {
			daemon.WriteError(w, err)
			return
		}
		out, err := a.use(r.Context(), req)
		if err != nil {
			resetError(w, err)
			return
		}
		daemon.WriteJSON(w, http.StatusOK, out)
	})
}

// unusedResets are the accounts' unused resets, reported and entered.
func unusedResets(accounts []model.Snapshot) []resets.Entry {
	out := []resets.Entry{}
	for _, s := range accounts {
		for _, r := range append(codex.SavedResets(s.Native), s.Resets...) {
			out = append(out, resets.Entry{Account: s.ID, SavedReset: r})
		}
	}
	return out
}

// openResets opens the store of entered resets in the state directory.
func openResets() (*resets.Store, error) {
	return resets.Open(filepath.Join(config.StateDir(), "resets.json"))
}

func attachResets(store *resets.Store, users map[string]resetUser, d *daemon.Daemon, srv *daemon.Server, logger *log.Logger) {
	a := &resetsAPI{store: store, users: users, log: logger, keys: map[string]string{},
		logPath: filepath.Join(config.StateDir(), "resets-used.jsonl"),
		resolve: func(account string) error {
			ids, err := d.Resolve([]string{account})
			if err == nil && (len(ids) != 1 || ids[0] != account) {
				err = fmt.Errorf("%w: %s", model.ErrUnknownAccount, account)
			}
			return err
		},
		refresh: func(ctx context.Context, account string) { _, _ = d.Get(ctx, account, true) },
		accounts: func(ctx context.Context) []model.Snapshot {
			all, _ := d.GetMany(ctx, d.IDs(), false)
			return all
		}}
	a.handlers(srv)
}

// ---- CLI ----

const resetsUsage = `usage: agent-quotas resets [--json]
       agent-quotas resets add ACCOUNT --expires TIME [--title TITLE]
       agent-quotas resets remove ID
       agent-quotas resets use ACCOUNT RESET_ID --yes [--by WHO] [--json]

Unused limit resets. Codex reports its own, and so does Claude with
claude.limit_resets on in the configuration. Without it, enter Claude's with
add (TIME is RFC 3339, or "2006-01-02 15:04" local time) to see them in
agent-status: one goes away when it expires, or when a reading shows it was
used. use spends a reported reset, which cannot be undone: it is for the
owner, and refuses to run inside a coding agent's session.`

func resetsUsageErr() int {
	fmt.Fprintln(os.Stderr, resetsUsage)
	return exitUsage
}

// agentMarker is the variable that says this process runs in a coding
// agent's session, or "".
func agentMarker() string {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "AI_AGENT", "PASEO_AGENT_ID"} {
		if os.Getenv(k) != "" {
			return k
		}
	}
	return ""
}

func parseWhen(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.ParseInLocation("2006-01-02 15:04", s, time.Local)
}

func cmdResets(ctx context.Context, args []string) int {
	verb := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
	}
	fs := newFlags("resets")
	asJSON := fs.Bool("json", false, "print JSON")
	expires := fs.String("expires", "", "add: when it expires")
	title := fs.String("title", "Full reset", "add: its name")
	yes := fs.Bool("yes", false, "use: yes, spend it")
	by := fs.String("by", "cli", "use: who asked, for the log")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, resetsUsage) }
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return exitUsage
	}
	c := newClient(2 * time.Minute)
	when := func(at *float64) string {
		if at == nil {
			return "no expiry given"
		}
		return "expires " + model.Time(*at).Local().Format("Mon 2 Jan 15:04")
	}
	switch {
	case verb == "" && len(pos) == 0:
		return listResets(ctx, *asJSON, when)
	case verb == "add" && len(pos) == 1:
		t, err := parseWhen(*expires)
		if err != nil {
			return resetsUsageErr()
		}
		var e resets.Entry
		req := resets.Entry{Account: pos[0], SavedReset: model.SavedReset{Title: *title, ExpiresAt: model.F(model.Unix(t))}}
		if err := c.Do(ctx, "POST", "/v1/resets", req, &e); err != nil {
			return clientErr(err)
		}
		fmt.Printf("%s  %s  %s, %s\n", e.ID, e.Account, e.Title, when(e.ExpiresAt))
	case verb == "remove" && len(pos) == 1:
		if err := c.Do(ctx, "DELETE", "/v1/resets/"+pos[0], nil, nil); err != nil {
			return clientErr(err)
		}
		fmt.Println("removed")
	case verb == "use" && len(pos) == 2:
		if k := agentMarker(); k != "" {
			fmt.Fprintf(os.Stderr, "agent-quotas: using a reset is the owner's decision, and this is a coding agent's session ($%s is set)\n", k)
			return exitFail
		}
		if !*yes {
			fmt.Fprintln(os.Stderr, "agent-quotas: this spends the reset for good; add --yes to go ahead")
			return exitUsage
		}
		var out UseResetAnswer
		if err := c.Do(ctx, "POST", "/v1/resets/use", UseResetRequest{Account: pos[0], Reset: pos[1], By: *by}, &out); err != nil {
			return clientErr(err)
		}
		if *asJSON {
			return printJSON(out)
		}
		fmt.Println(out.Message)
	default:
		return resetsUsageErr()
	}
	return exitOK
}

// listResets prints every account's unused resets, reported and entered.
func listResets(ctx context.Context, asJSON bool, when func(*float64) string) int {
	doc, code := readDocument(ctx, nil, false, false)
	if code != exitOK {
		return code
	}
	out := unusedResets(doc.Accounts)
	if asJSON {
		return printJSON(out)
	}
	if len(out) == 0 {
		fmt.Println("no unused resets")
	}
	for _, e := range out {
		fmt.Printf("%s  %s  %s, %s\n", e.ID, e.Account, e.Title, when(e.ExpiresAt))
	}
	return exitOK
}
