package main

// The quota reserve: the last share of some accounts' quota, kept free for
// the user's own sessions. agent-desk owns the setting and sends its entries
// (PUT /v1/reserve); this daemon acts on them once a minute, as part of the
// pause watcher (pausewatch.go):
//
//   - an account used past its share is held like one of PUT /v1/holds, so
//     auto-continue resumes nobody onto it;
//   - the Paseo agents running on it are interrupted and paused (why
//     reserve, until clear);
//   - such a pause ends once the account the agent is on has room again: its
//     window reset, the entry changed or ended, or a Codex agent's login
//     moved to another account.
//
// The entries are kept on disk, so a restart of either program does not
// release the reserve; without a word from the desk they lapse after
// reserveTTL.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/pause"
)

const (
	// reserveTTL is how long the entries last without being sent again.
	reserveTTL = 24 * time.Hour
	// reserveSave: unchanged entries are written again this often, to keep
	// their time on disk.
	reserveSave = time.Hour
	// An account within reserveNear points of its line is read again once
	// its reading is reserveStale old, so a busy agent overshoots by little.
	reserveNear  = 5.0
	reserveStale = 50 * time.Second
	reserveRead  = 30 * time.Second
	// reserveMax is the largest share an account may keep.
	reserveMax = 50.0
)

// ReserveEntry keeps Percent of an account's window free. Account may be
// "<provider>:all"; an empty Window is every window.
type ReserveEntry struct {
	Account string     `json:"account"`
	Window  string     `json:"window,omitempty"`
	Percent float64    `json:"percent"`
	Until   *time.Time `json:"until,omitempty"`
}

// ReserveReached is an account past its reserve: which windows, and when the
// last of them resets.
type ReserveReached struct {
	Why   string     `json:"why"`
	Until *time.Time `json:"until,omitempty"`
}

// ReserveDocument is the body of PUT /v1/reserve (Entries alone) and the
// answer of GET.
type ReserveDocument struct {
	SchemaVersion int `json:"schema_version,omitempty"`
	// Entries, the most specific first: the first that matches an
	// account's window counts.
	Entries []ReserveEntry            `json:"entries"`
	Sent    *time.Time                `json:"sent,omitempty"`
	Reached map[string]ReserveReached `json:"reached,omitempty"`
}

func reservePath() string { return filepath.Join(config.StateDir(), "reserve.json") }

// reserver keeps the entries and the accounts past their reserve.
type reserver struct {
	path string // "" keeps nothing on disk
	now  func() time.Time
	ids  func() []string
	// snap reads an account, again first when its reading is older than age
	// (0: as it is).
	snap  func(ctx context.Context, id string, age time.Duration) (model.Snapshot, error)
	holds *holdSet
	// lifted is told an account that is no longer held.
	lifted func(id string)
	kick   chan struct{}

	mu      sync.Mutex
	entries []ReserveEntry
	sent    time.Time
	saved   time.Time
	reached map[string]ReserveReached
	checked bool // a pass has run since the start
}

func openReserve(path string) (*reserver, error) {
	r := &reserver{path: path, now: time.Now, kick: make(chan struct{}, 1)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var doc ReserveDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Sent != nil {
		r.entries, r.sent, r.saved = doc.Entries, *doc.Sent, *doc.Sent
	}
	return r, nil
}

func validReserve(entries []ReserveEntry) error {
	for _, e := range entries {
		if _, _, ok := model.SplitID(e.Account); !ok {
			return fmt.Errorf("reserve: %q is not an account id", e.Account)
		}
		if !(e.Percent >= 0 && e.Percent <= reserveMax) {
			return fmt.Errorf("reserve: %s: the share is a percent from 0 to %v", e.Account, reserveMax)
		}
	}
	return nil
}

// set replaces the entries, and has them acted on at once when they changed.
func (r *reserver) set(entries []ReserveEntry) error {
	if entries == nil {
		entries = []ReserveEntry{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	changed := len(entries)+len(r.entries) > 0 && !reflect.DeepEqual(entries, r.entries) || r.lapsed(now)
	r.entries, r.sent = entries, now
	if changed {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
	if r.path == "" || !changed && now.Sub(r.saved) < reserveSave {
		return nil
	}
	data, err := json.MarshalIndent(ReserveDocument{Entries: entries, Sent: &now}, "", "  ")
	if err != nil {
		return err
	}
	if err := daemon.WriteFileAtomic(r.path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	r.saved = now
	return nil
}

func (r *reserver) lapsed(now time.Time) bool { return now.Sub(r.sent) >= reserveTTL }

func (r *reserver) document() ReserveDocument {
	r.mu.Lock()
	defer r.mu.Unlock()
	doc := ReserveDocument{SchemaVersion: model.SchemaVersion, Entries: []ReserveEntry{}, Reached: map[string]ReserveReached{}}
	if !r.sent.IsZero() {
		sent := r.sent
		doc.Sent = &sent
	}
	if !r.lapsed(r.now()) {
		doc.Entries = append(doc.Entries, r.entries...)
	}
	for id, x := range r.reached {
		doc.Reached[id] = x
	}
	return doc
}

// known reports whether a pass has run, so that an account not held is known
// to be clear.
func (r *reserver) known() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checked
}

// kept is the share entries keep of an account's window.
func kept(entries []ReserveEntry, id, window string, now time.Time) float64 {
	provider, _, _ := model.SplitID(id)
	for _, e := range entries {
		if (e.Account == id || e.Account == provider+":all") && (e.Window == "" || e.Window == window) &&
			(e.Until == nil || now.Before(*e.Until)) {
			return e.Percent
		}
	}
	return 0
}

// past says which of an account's windows are past their share, and until
// when; near, that none is but one is close to it.
func past(entries []ReserveEntry, s model.Snapshot, now time.Time) (reached *ReserveReached, near bool) {
	var whys []string
	var until *time.Time
	for _, w := range s.Windows {
		share := kept(entries, s.ID, w.Window, now)
		if w.Scope != model.ScopeAccount || w.UsedPercent == nil || share <= 0 {
			continue
		}
		var reset *time.Time
		if w.ResetsAt != nil {
			t := model.Time(*w.ResetsAt)
			if !t.After(now) {
				near = near || *w.UsedPercent >= 100-share-reserveNear
				continue // it has reset since the reading
			}
			reset = &t
		}
		if *w.UsedPercent < 100-share {
			near = near || *w.UsedPercent >= 100-share-reserveNear
			continue
		}
		whys = append(whys, fmt.Sprintf("%s at %.0f%%, past the %s%% kept", w.Window, *w.UsedPercent, strconv.FormatFloat(share, 'f', -1, 64)))
		if reset != nil && (until == nil || reset.After(*until)) {
			until = reset
		}
	}
	if len(whys) == 0 {
		return nil, near
	}
	return &ReserveReached{Why: strings.Join(whys, "; "), Until: until}, false
}

// check finds the accounts past their reserve and holds them.
func (r *reserver) check(ctx context.Context) map[string]ReserveReached {
	r.mu.Lock()
	now := r.now()
	entries := r.entries
	if r.lapsed(now) {
		entries = nil
	}
	r.mu.Unlock()

	reached := map[string]ReserveReached{}
	if len(entries) > 0 {
		for _, id := range r.ids() {
			s, err := r.snap(ctx, id, 0)
			if err != nil {
				continue
			}
			x, near := past(entries, s, now)
			if near && s.Verdict != model.Blocked && (s.FetchedAt == nil || now.Sub(model.Time(*s.FetchedAt)) >= reserveStale) {
				rctx, cancel := context.WithTimeout(ctx, reserveRead)
				if again, err := r.snap(rctx, id, reserveStale); err == nil {
					x, _ = past(entries, again, now)
				}
				cancel()
			}
			if x != nil {
				reached[id] = *x
			}
		}
	}
	holds := map[string]Hold{}
	for id, x := range reached {
		holds[id] = Hold{Account: id, Until: x.Until, Why: "quota reserve: " + x.Why}
	}
	lifted := r.holds.setReserve(holds)

	r.mu.Lock()
	r.reached, r.checked = reached, true
	r.mu.Unlock()
	for _, id := range lifted {
		if r.lifted != nil {
			r.lifted(id)
		}
	}
	return reached
}

// reserveRound checks the reserve and pauses the agents running on an
// account past it.
func (p *pauser) reserveRound(ctx context.Context) {
	if p.reserve == nil {
		return
	}
	reached := p.reserve.check(ctx)
	if len(reached) == 0 {
		return
	}
	homes := []string{""}
	if p.cfg != nil && len(p.cfg.Paseo.Homes) > 0 {
		homes = p.cfg.Paseo.Homes
	}
	for _, h := range homes {
		home := p.eng.ResolveHome(h)
		for _, record := range p.eng.Running(home) {
			if ctx.Err() != nil {
				return
			}
			id, _ := record.String("id")
			account, err := p.accountOf(home, record)
			if err != nil {
				continue
			}
			x, ok := reached[account]
			if !ok {
				continue
			}
			if err := p.reservePause(ctx, id, home, account, x); err != nil {
				p.logf("reserve: pausing %s on %s: %v", id, account, err)
			}
		}
	}
}

var errNotRunning = errors.New("agent is not running")

func (p *pauser) reservePause(ctx context.Context, id, home, account string, x ReserveReached) error {
	if prev, ok := p.store.Get(id); ok && prev.Why == pause.WhyUser {
		// Something woke an agent the user paused: back to that pause.
		if err := p.cli.Stop(ctx, id, home); err != nil {
			return err
		}
		p.logf("reserve: stopped %s on %s (%s); its pause goes on", id, account, x.Why)
		return nil
	}
	_, err := p.start(ctx, PauseRequest{onlyRunning: true, Pause: pause.Pause{Agent: id, Home: home, Why: pause.WhyReserve,
		SetBy: "reserve", At: p.clock(), Account: account, Detail: account + ": " + x.Why, Until: pause.Until{Clear: true}}})
	if errors.Is(err, errNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	p.logf("reserve: paused %s on %s (%s)", id, account, x.Why)
	return nil
}

// autoContinues reports whether auto-continue is on for an agent.
func (p *pauser) autoContinues(agent, home string) (bool, error) {
	regs, err := p.eng.Registrations()
	if err != nil {
		return false, err
	}
	for _, r := range regs {
		if r.AgentID == agent && p.eng.ResolveHome(r.Home) == home {
			return r.Enabled, nil
		}
	}
	return false, nil
}

func (r *reserver) handlers(srv *daemon.Server) {
	srv.Handle("GET /v1/reserve", func(w http.ResponseWriter, _ *http.Request) {
		daemon.WriteJSON(w, http.StatusOK, r.document())
	})
	srv.Handle("PUT /v1/reserve", func(w http.ResponseWriter, req *http.Request) {
		var doc ReserveDocument
		if err := daemon.ReadJSON(req, &doc); err != nil {
			daemon.WriteError(w, err)
			return
		}
		if err := validReserve(doc.Entries); err != nil {
			daemon.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := r.set(doc.Entries); err != nil {
			daemon.WriteError(w, err)
			return
		}
		daemon.WriteJSON(w, http.StatusOK, r.document())
	})
}

// cmdReserve prints what the reserve keeps and who is past it.
func cmdReserve(ctx context.Context, args []string) int {
	fs := newFlags("reserve")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: agent-quotas reserve [--json]") }
	if pos, err := parseInterspersed(fs, args); err != nil || len(pos) > 0 {
		fs.Usage()
		return exitUsage
	}
	var doc ReserveDocument
	if err := newClient(time.Minute).Do(ctx, "GET", "/v1/reserve", nil, &doc); err != nil {
		return clientErr(err)
	}
	if *asJSON {
		return printJSON(doc)
	}
	if len(doc.Entries) == 0 {
		fmt.Println("no account keeps a reserve")
	}
	for _, e := range doc.Entries {
		window, until := "every window", ""
		if e.Window != "" {
			window = e.Window
		}
		if e.Until != nil {
			until = ", until " + e.Until.Local().Format("Mon 2 Jan 15:04")
		}
		fmt.Printf("%s\t%s\t%v%% kept%s\n", e.Account, window, e.Percent, until)
	}
	var ids []string
	for id := range doc.Reached {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		clear := ""
		if t := doc.Reached[id].Until; t != nil {
			clear = "; clear at " + t.Local().Format("Mon 15:04")
		}
		fmt.Printf("%s is past its reserve: %s%s\n", id, doc.Reached[id].Why, clear)
	}
	return exitOK
}
