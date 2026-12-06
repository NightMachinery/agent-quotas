package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/creds"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// SourceTurns is the snapshot source of a seat read from OpenCode's turns.
const SourceTurns = "opencode-turns"

// Reader serves one account per OpenCode provider.
type Reader struct {
	cfg    *config.Config
	runner procx.Runner
	http   *http.Client
	// discover lists the seats; tests replace it.
	discover func() ([]Provider, error)
	// openRouterURL overrides OpenRouter's API base (tests).
	openRouterURL string
	// lookPathFn finds a binary (tests replace it).
	lookPathFn func(string) (string, error)
	// logf logs what the user may need to see later (a probe's error).
	logf func(format string, args ...any)
	// store holds the AccessKey; nil means the macOS Keychain (tests
	// replace it).
	store creds.Store

	probeMu    sync.Mutex
	probeLocks map[string]*sync.Mutex
}

func (r *Reader) probeLock(id string) *sync.Mutex {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probeLocks == nil {
		r.probeLocks = map[string]*sync.Mutex{}
	}
	if r.probeLocks[id] == nil {
		r.probeLocks[id] = &sync.Mutex{}
	}
	return r.probeLocks[id]
}

// NewReader builds the OpenCode reader.
func NewReader(cfg *config.Config, runner procx.Runner, client *http.Client) *Reader {
	r := &Reader{cfg: cfg, runner: runner, http: client,
		logf: log.New(os.Stderr, "agent-quotas: ", log.LstdFlags).Printf}
	r.discover = func() ([]Provider, error) { return Discover(cfg) }
	return r
}

// Provider implements model.Reader.
func (r *Reader) Provider() string { return model.OpenCode }

// Accounts implements model.Reader.
func (r *Reader) Accounts(ctx context.Context) ([]model.AccountRef, error) {
	provs, err := r.discover()
	refs := make([]model.AccountRef, 0, len(provs))
	for _, p := range provs {
		refs = append(refs, model.AccountRef{ID: model.ID(model.OpenCode, p.ID), Provider: model.OpenCode, Name: p.ID,
			Extra: map[string]string{"kind": p.Kind, "label": p.Label}})
	}
	return refs, err
}

// DB is OpenCode's database for this config.
func (r *Reader) DB() DB {
	return DB{Path: DBPath(DataDir(r.cfg)), Sqlite3: r.cfg.OpenCode.Sqlite3, Runner: r.runner,
		Timeout: time.Duration(r.cfg.OpenCode.TimeoutS) * time.Second}
}

func (r *Reader) provider(name string) (Provider, error) {
	provs, _ := r.discover()
	for _, p := range provs {
		if p.ID == name {
			return p, nil
		}
	}
	return Provider{}, fmt.Errorf("%w: %s", model.ErrUnknownAccount, model.ID(model.OpenCode, name))
}

// Native is the snapshot's native row: the account object agent-status
// shows (the shape of an Antigravity row: buckets and display fields), plus
// what the verdict was built from.
type Native struct {
	Account string `json:"account"`
	Label   string `json:"label"`
	// DisplayName is the card's title: the label alone, since an OpenCode
	// seat's label already names it.
	DisplayName string `json:"_display_name"`
	// DisplayCredit is the balance agent-status shows once, as a figure.
	DisplayCredit *model.Credit `json:"_display_credit,omitempty"`
	Tier          *string       `json:"tier"`
	Email         *string       `json:"email"`
	Error         *string       `json:"error"`
	Buckets       []bucket      `json:"buckets"`
	State         string        `json:"_display_state"`
	Source        string        `json:"_display_source"`
	Notes         [][2]string   `json:"_display_notes"`
	Kind          string        `json:"kind"`
	Verdict       string        `json:"verdict"`
	// LastTurn is the newest OpenCode turn on this provider that says
	// something about quota (a success or a quota failure).
	LastTurn *Turn `json:"last_turn,omitempty"`
	// FailureCredits is the account's total credits when LastTurn's quota
	// failure was first seen: credits bought after it clear the failure.
	FailureCredits *float64      `json:"failure_credits,omitempty"`
	Credit         *model.Credit `json:"credit,omitempty"`
	// Probe is the probing of LastTurn's quota failure (turns seats).
	Probe *ProbeState `json:"probe,omitempty"`
	// Connect names what would show more of this seat on its card: a
	// credential the dashboard's Connect dialog adds (ConnectAlibaba), or
	// the CLI sign-in (LoginAlibabaCLI); "" when nothing is missing.
	Connect string `json:"_display_connect,omitempty"`
	// Credentials names every credential that shows more of this seat,
	// present or not: the dashboard puts a Connect button on its tile.
	Credentials []string `json:"credentials,omitempty"`
	// SeatNotice says why a connected AccessKey gives no exact Credits (no
	// Team seat, or Alibaba's refusal), for the Spend page's tile.
	SeatNotice string `json:"_seat_notice,omitempty"`
	// Login names a sign-in that would show this seat's own usage
	// (LoginAlibabaCLI): the dashboard's tile offers it.
	Login string `json:"_login,omitempty"`
}

// LoginAlibabaCLI is the sign-in a Token Plan seat needs for its usage when
// Alibaba's CLI is installed but signed out; agent-desk runs it as
// bl auth login --oauth --console-site international.
const LoginAlibabaCLI = "alibaba-cli"

// ConnectOpenRouter is the credential that widens an OpenRouter seat's
// spend history to the whole account: a management key.
const ConnectOpenRouter = "openrouter-management"

// ConnectAlibaba is the credential a Token Plan seat needs for its exact
// Credits: the /v1/credentials name of an Alibaba AccessKey.
const ConnectAlibaba = "alibaba-accesskey"

type bucket struct {
	ID       string   `json:"bucket_id"`
	Group    string   `json:"group"`
	Used     *float64 `json:"used_percent"`
	ResetsAt *float64 `json:"resets_at"`
	Family   string   `json:"_display_family"`
	Window   string   `json:"_display_window"`
}

// Read implements model.Reader.
func (r *Reader) Read(ctx context.Context, ref model.AccountRef, opts model.ReadOptions) (model.Snapshot, error) {
	now := opts.Clock()
	p, err := r.provider(ref.Name)
	if err != nil {
		return model.Snapshot{}, err
	}
	snap := model.Snapshot{ID: ref.ID, Provider: model.OpenCode, Name: p.ID, Label: p.Label,
		Verdict: model.Unknown, BlockedReasons: []string{}, Windows: []model.Window{}, Notes: []model.Note{}}
	nowS := model.Unix(now)
	snap.FetchedAt = &nowS

	// The newest turn on this provider that tells success from a limit.
	var last *Turn
	turns, terr := r.DB().Recent(ctx, now.AddDate(0, 0, -r.cfg.OpenCode.LookbackDays), 4000)
	if terr == nil {
		if t, ok := Latest(turns)[p.ID]; ok {
			last = &t
		}
	}

	var prev *Native
	if opts.Previous != nil && len(opts.Previous.Native) > 0 {
		var n Native
		if json.Unmarshal(opts.Previous.Native, &n) == nil {
			prev = &n
		}
	}

	var probe *ProbeState
	var connect string // a credential that would show more
	var seatNotice string
	var login string // a sign-in that would show more
	switch p.Kind {
	case KindOpenRouter:
		if err := r.readOpenRouter(ctx, p, &snap, last, prev, now); err != nil {
			return model.Snapshot{}, err
		}
		if terr != nil && !errors.Is(terr, ErrNoDB) {
			snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning, Text: "OpenCode turns unreadable: " + terr.Error()})
		}
	default:
		if terr != nil {
			if errors.Is(terr, ErrNoDB) {
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Info, Text: "no OpenCode turns on this machine yet"})
			} else {
				return model.Snapshot{}, terr
			}
		}
		if IsTokenPlan(p) {
			// The seat API's exact Credits first, then bl's percentages,
			// then what OpenCode's calls suggest.
			seat, equity, serr := r.readSeatCredits(ctx)
			switch {
			case serr == nil:
				applySeatCredits(&snap, seat, equity, now)
			case errors.Is(serr, errNoAccessKey):
				connect = ConnectAlibaba
			case errors.Is(serr, errNoSeat):
				seatNotice = "The AccessKey works, but Alibaba lists no Token Plan Team seat: a Personal plan's Credits have no AccessKey API (sign in the bl CLI for the console's usage percentage)"
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Info, Text: seatNotice})
			default:
				seatNotice = "Exact Credits unreadable (" + clipText(serr.Error()) + ")"
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning, Text: seatNotice})
			}
			if serr == nil {
				if last != nil && last.Outcome == "ok" {
					snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
						Text: "Last call OK " + when(time.Unix(int64(last.At), 0), now)})
				}
				break
			}
			windows, ok, err := r.readPlanUsage(ctx)
			switch {
			case ok:
				// The plan's own reading: no need to guess from turns or
				// probe, nor to suggest a key (which reads Team seats only).
				connect = ""
				applyPlanUsage(&snap, windows)
				if last != nil && last.Outcome == "ok" {
					snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
						Text: "Last call OK " + when(time.Unix(int64(last.At), 0), now)})
				}
			case err == nil:
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
					Text: "Alibaba's CLI returned no usage for this plan"})
			case errors.Is(err, errBlSignedOut):
				// Signing bl in is what shows the usage; it outranks the key.
				login, connect = LoginAlibabaCLI, LoginAlibabaCLI
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning,
					Text: "Alibaba's CLI is signed out, so the plan's usage is unknown; judging by OpenCode's calls. Sign it in: " +
						"the Spend page's Sign in button, or bl auth login --oauth --console-site international"})
			case !errors.Is(err, errNoBl):
				snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning,
					Text: "Plan usage unreadable (" + err.Error() + "); judging by OpenCode's calls"})
			}
			if ok {
				break
			}
		}
		probe = r.readTurns(ctx, p, &snap, last, prev, now)
	}
	snap.Native = nativeRow(p, snap, last, prev, probe, connect, seatNotice, login)
	return snap, nil
}

// failureCleared reports whether a quota failure no longer holds: its
// limit's reset time has passed, or credits were bought since it was seen.
func failureCleared(t Turn, baseline *float64, credits *ORCredits, now time.Time) (bool, string) {
	if t.ResetsAt > 0 && model.Unix(now) >= t.ResetsAt {
		return true, "its limit reset " + when(time.Unix(int64(t.ResetsAt), 0), now)
	}
	if baseline != nil && credits != nil && credits.TotalCredits > *baseline+1e-9 {
		return true, "credits were added"
	}
	return false, ""
}

func (r *Reader) readOpenRouter(ctx context.Context, p Provider, snap *model.Snapshot, last *Turn, prev *Native, now time.Time) error {
	key, err := p.APIKey(r.cfg)
	if err != nil {
		snap.Verdict = model.SignedOut
		snap.Error = model.S(err.Error())
		return nil
	}
	api := OpenRouter{HTTP: r.http, BaseURL: p.BaseURL}
	if !isOpenRouterURL(p.BaseURL) {
		api.BaseURL = ""
	}
	if r.openRouterURL != "" {
		api.BaseURL = r.openRouterURL
	}
	k, err := api.Key(ctx, key)
	if err != nil {
		var h *HTTPError
		if errors.As(err, &h) && h.Status == 401 {
			snap.Verdict = model.SignedOut
			snap.Error = model.S("OpenRouter rejected the key: " + h.Msg)
			return nil
		}
		return err
	}
	credits, err := api.Credits(ctx, key)
	if err != nil {
		return err
	}
	snap.Source = "api"
	if k.IsFreeTier {
		snap.Plan = model.S("free tier")
	} else {
		snap.Plan = model.S("credits")
	}
	var reasons []string
	var until []float64
	block := func(reason string, at *float64) {
		reasons = append(reasons, reason)
		if at != nil {
			until = append(until, *at)
		}
	}
	if credits != nil {
		c := &model.Credit{Currency: "USD", Total: credits.TotalCredits, Used: credits.TotalUsage,
			Remaining: credits.TotalCredits - credits.TotalUsage}
		c.SpentToday, c.SpentWeek, c.SpentMonth = fp(k.UsageDaily), fp(k.UsageWeekly), fp(k.UsageMonthly)
		snap.Credit = c
		// The credit left and the spend are what matter; the share used of
		// everything ever bought says nothing useful, so no window shows it.
		if c.Remaining <= 0 {
			block("credits used up", nil)
		}
	} else {
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
			Text: "account credits unreadable with this key (/credits needs a management key)"})
	}
	if k.Limit != nil && k.LimitRemaining != nil && *k.Limit > 0 {
		interval := ""
		if k.LimitReset != nil {
			interval = *k.LimitReset
		}
		w := model.Window{Key: "key-limit", Family: "OpenRouter", Window: orDefault(interval, "lifetime"),
			Label: "key limit", Scope: model.ScopeAccount,
			UsedPercent: fp(clamp(100 * (*k.Limit - *k.LimitRemaining) / *k.Limit))}
		if t, ok := nextReset(interval, now); ok {
			w.ResetsAt = fp(float64(t.Unix()))
		}
		w.Blocking = *k.LimitRemaining <= 0
		snap.Windows = append(snap.Windows, w)
		if w.Blocking {
			block("key limit reached", w.ResetsAt)
		}
	}
	for _, b := range k.Budgets {
		if b.LimitUSD <= 0 {
			continue
		}
		interval := "lifetime"
		if b.ResetInterval != nil {
			interval = *b.ResetInterval
		}
		w := model.Window{Key: "budget-" + b.Scope, Family: "OpenRouter", Window: interval,
			Label: strings.ReplaceAll(b.Scope, "_", " ") + " budget", Scope: model.ScopeAccount,
			UsedPercent: fp(clamp(100 * b.SpendUSD / b.LimitUSD))}
		if b.ResetsAt != nil {
			if t, err := time.Parse(time.RFC3339, *b.ResetsAt); err == nil {
				w.ResetsAt = fp(float64(t.Unix()))
			}
		}
		w.Blocking = b.RemainingUSD <= 0
		snap.Windows = append(snap.Windows, w)
		if w.Blocking {
			block(w.Label+" reached", w.ResetsAt)
		}
	}
	if f := k.FreeDaily; f != nil && f.Limit > 0 {
		t, _ := nextReset("daily", now)
		w := model.Window{Key: "free-daily", Family: "free models", Window: "daily", Label: "free-model requests",
			Scope: model.ScopeModel, UsedPercent: fp(clamp(100 * float64(f.Used) / float64(f.Limit))),
			ResetsAt: fp(float64(t.Unix())), Blocking: f.Remaining <= 0}
		snap.Windows = append(snap.Windows, w)
	}
	if last != nil && last.Outcome == "quota" {
		baseline := (*float64)(nil)
		if prev != nil && prev.LastTurn != nil && prev.LastTurn.ID == last.ID && prev.FailureCredits != nil {
			baseline = prev.FailureCredits
		} else if credits != nil {
			baseline = fp(credits.TotalCredits)
		}
		if ok, why := failureCleared(*last, baseline, credits, now); ok {
			snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
				Text: "Quota back: " + why})
		} else {
			var at *float64
			if last.ResetsAt > 0 {
				at = fp(last.ResetsAt)
			}
			block("Out of quota since "+clock(time.Unix(int64(last.At), 0), now)+": "+shortMessage(*last), at)
		}
	}
	if len(reasons) > 0 {
		snap.Verdict = model.Blocked
		snap.BlockedReasons = reasons
		if len(until) == len(reasons) && len(until) > 0 {
			latest := until[0]
			for _, u := range until {
				latest = max(latest, u)
			}
			snap.BlockedUntil = &latest
		}
	} else {
		snap.Verdict = model.Usable
	}
	return nil
}

// readTurns is the verdict of a seat with no usage API: the newest turn's
// outcome. A quota failure blocks until its reset (from the error, or the
// configured monthly reset), or until a probe succeeds; after that reset the
// seat is presumed usable. It returns the probe state to carry.
func (r *Reader) readTurns(ctx context.Context, p Provider, snap *model.Snapshot, last *Turn, prev *Native, now time.Time) *ProbeState {
	snap.Source = SourceTurns
	if last == nil {
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
			Text: fmt.Sprintf("No OpenCode call in the last %d days", r.cfg.OpenCode.LookbackDays)})
		return nil
	}
	at := time.Unix(int64(last.At), 0)
	if last.Outcome == "ok" {
		snap.Verdict = model.Usable
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Info, Text: "Last call OK " + when(at, now)})
		return nil
	}
	resets := last.ResetsAt
	if resets == 0 && !p.MonthlyReset.IsZero() {
		resets = float64(nextMonthly(p.MonthlyReset, at).Unix())
	}
	if resets > 0 && model.Unix(now) >= resets {
		snap.Verdict = model.Usable
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning,
			Text: "Presumed back: ran out " + when(at, now) + ", and the plan reset " + when(time.Unix(int64(resets), 0), now)})
		return nil
	}
	var prevProbe *ProbeState
	if prev != nil {
		prevProbe = prev.Probe
	}
	st, _ := r.probeFailure(ctx, p, *last, prevProbe, now)
	if st.Outcome == ProbeOK {
		snap.Verdict = model.Usable
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
			Text: "Quota back: a check " + when(time.Unix(int64(st.LastAt), 0), now) + " succeeded"})
		return &st
	}
	snap.Verdict = model.Blocked
	snap.BlockedReasons = []string{"Out of quota since " + clock(at, now) + ": " + shortMessage(*last)}
	if resets > 0 {
		snap.BlockedUntil = fp(resets)
	}
	switch {
	case !p.Probe:
		if resets == 0 {
			snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning,
				Text: "Reset unknown and checks are off: set monthly_reset in agent-quotas' config"})
		}
	case st.Count == 0:
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Info,
			Text: "Next check " + when(st.NextProbe(last.At), now)})
	default:
		sev := model.Info
		if st.Outcome == ProbeError {
			sev = model.Warning
		}
		snap.Notes = append(snap.Notes, model.Note{Severity: sev,
			Text: fmt.Sprintf("Checked %s: %s. Next check %s", when(time.Unix(int64(st.LastAt), 0), now),
				probeText(st), when(st.NextProbe(last.At), now))})
	}
	return &st
}

func probeText(st ProbeState) string {
	switch st.Outcome {
	case ProbeQuota:
		return "still out of quota"
	case ProbeError:
		return "the check failed (" + st.Message + ")"
	}
	return st.Outcome
}

// nextMonthly is the first monthly repetition of anchor after t.
func nextMonthly(anchor, t time.Time) time.Time {
	months := (t.Year()-anchor.Year())*12 + int(t.Month()-anchor.Month())
	for _, m := range []int{months - 1, months, months + 1} {
		if c := anchor.AddDate(0, m, 0); c.After(t) {
			return c
		}
	}
	return anchor.AddDate(0, months+2, 0)
}

func shortMessage(t Turn) string {
	msg := t.Message
	if msg == "" {
		msg = t.ErrorType
	}
	if i := strings.IndexAny(msg, ".\n"); i > 20 {
		msg = msg[:i]
	}
	if len(msg) > 120 {
		msg = msg[:120] + "…"
	}
	if t.Status > 0 {
		msg = fmt.Sprintf("%s (HTTP %d)", msg, t.Status)
	}
	return msg
}

func nativeRow(p Provider, s model.Snapshot, last *Turn, prev *Native, probe *ProbeState, connect, seatNotice, login string) json.RawMessage {
	n := Native{Account: p.ID, Label: p.Label, DisplayName: p.Label, Error: s.Error, Buckets: []bucket{}, Notes: [][2]string{},
		Kind: p.Kind, Verdict: s.Verdict, LastTurn: last, Credit: s.Credit, Tier: s.Plan, Probe: probe, Connect: connect, SeatNotice: seatNotice,
		Login: login}
	switch {
	case p.Kind == KindOpenRouter:
		n.Credentials = []string{ConnectOpenRouter}
	case IsTokenPlan(p):
		n.Credentials = []string{ConnectAlibaba}
	}
	n.State = map[string]string{model.Usable: "usable", model.Blocked: "blocked", model.Unknown: "unknown",
		model.SignedOut: "no API key"}[s.Verdict]
	if s.Error != nil {
		n.State = "unavailable"
	}
	n.Source = map[string]string{"api": "OpenRouter API", SourceTurns: "OpenCode calls", SourcePlanUsage: "Alibaba CLI",
		SourceSeatAPI: "Alibaba API"}[s.Source]
	if last != nil && last.Outcome == "quota" {
		switch {
		case prev != nil && prev.LastTurn != nil && prev.LastTurn.ID == last.ID && prev.FailureCredits != nil:
			n.FailureCredits = prev.FailureCredits
		case s.Credit != nil:
			n.FailureCredits = fp(s.Credit.Total)
		}
	}
	for _, w := range s.Windows {
		if w.Key == "credits" && s.Credit != nil {
			continue // shown once, as the credit figure
		}
		n.Buckets = append(n.Buckets, bucket{ID: w.Key, Group: w.Family, Used: w.UsedPercent, ResetsAt: w.ResetsAt,
			Family: w.Family, Window: w.Window})
	}
	if s.Credit != nil {
		// The balance is shown once, as a figure (agent-status' credit),
		// not also as a tier chip and a note.
		n.Tier = nil
		n.DisplayCredit = s.Credit
	}
	for _, r := range s.BlockedReasons {
		n.Notes = append(n.Notes, [2]string{"alarm", r})
	}
	for _, note := range s.Notes {
		n.Notes = append(n.Notes, [2]string{note.Severity, note.Text})
	}
	data, _ := json.Marshal(n)
	return data
}

// UsableFor is the seat's verdict as auto-continue reads it: usable or
// blocked, and an error for unknown (postpone, never guess).
func UsableFor(s model.Snapshot) (bool, error) {
	switch s.Verdict {
	case model.Usable:
		return true, nil
	case model.Blocked, model.SignedOut:
		return false, nil
	}
	return false, fmt.Errorf("%s: quota unknown", s.ID)
}

// SeatOf is the account of an OpenCode model: its provider prefix
// ("openrouter/z-ai/glm-5.4" is opencode:openrouter). ok is false for a
// model without one.
func SeatOf(modelID string) (string, bool) {
	prefix, _, ok := strings.Cut(modelID, "/")
	if !ok || prefix == "" {
		return "", false
	}
	return model.ID(model.OpenCode, prefix), true
}

func fp(f float64) *float64 { return &f }

func clamp(f float64) float64 { return min(100, max(0, f)) }

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// clock is a time as a person reads it on a status card: "17:50" today,
// "Fri 4 Dec 17:50" another day.
func clock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Mon 2 Jan 15:04")
}

// when is clock with its preposition: "at 17:50", "on Fri 4 Dec 17:50".
func when(t, now time.Time) string {
	c := clock(t, now)
	if strings.Contains(c, " ") {
		return "on " + c
	}
	return "at " + c
}
