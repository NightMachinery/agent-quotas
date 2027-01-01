package main

// Holds: accounts another tool asks auto-continue to leave alone for now,
// though agent-quotas reads them as usable. The quota reserve (reserve.go)
// holds the accounts past it here too; an agent-desk from before it moved
// into this daemon sends them every minute.
//
// A hold affects only the auto-continue engines (Paseo and native): the
// accounts' verdicts, the keeper's seats and every listing stay as read.
// Each PUT replaces the whole set, which lapses holdTTL after the last one
// unless renewed, so a sender that stops sending releases its holds.

import (
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
)

// holdTTL is how long a set of holds lasts without being sent again.
const holdTTL = 5 * time.Minute

// Hold is one held account: Until is when it lifts on its own (nil for
// "until the next set"), Why says what for.
type Hold struct {
	Account string     `json:"account"`
	Until   *time.Time `json:"until,omitempty"`
	Why     string     `json:"why,omitempty"`
}

// HoldsDocument is the body of PUT /v1/holds and the answer of GET.
type HoldsDocument struct {
	SchemaVersion int    `json:"schema_version,omitempty"`
	Holds         []Hold `json:"holds"`
	// Expires is when the set lapses unless sent again (GET only).
	Expires *time.Time `json:"expires,omitempty"`
}

func (x Hold) active(now time.Time) bool { return x.Until == nil || now.Before(*x.Until) }

type holdSet struct {
	mu      sync.Mutex
	holds   map[string]Hold
	expires time.Time
	// reserve is the accounts past their quota reserve (reserve.go), found
	// anew every minute by this daemon, so they do not lapse.
	reserve map[string]Hold
	now     func() time.Time
}

func newHoldSet() *holdSet { return &holdSet{holds: map[string]Hold{}, now: time.Now} }

// held reports whether account id is held now.
func (h *holdSet) held(id string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if hold, ok := h.reserve[id]; ok && hold.active(now) {
		return true
	}
	if !now.Before(h.expires) {
		return false
	}
	hold, ok := h.holds[id]
	return ok && hold.active(now)
}

// setReserve replaces the accounts past their quota reserve and returns
// those it lifts.
func (h *holdSet) setReserve(holds map[string]Hold) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var lifted []string
	for id := range h.reserve {
		if _, ok := holds[id]; !ok {
			lifted = append(lifted, id)
		}
	}
	h.reserve = holds
	sort.Strings(lifted)
	return lifted
}

// replace installs a new set and returns the accounts it lifts.
func (h *holdSet) replace(holds []Hold) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	next := map[string]Hold{}
	for _, x := range holds {
		if x.Account != "" && x.active(now) {
			next[x.Account] = x
		}
	}
	var lifted []string
	if now.Before(h.expires) {
		for id := range h.holds {
			if _, ok := next[id]; !ok {
				lifted = append(lifted, id)
			}
		}
	}
	h.holds, h.expires = next, now.Add(holdTTL)
	sort.Strings(lifted)
	return lifted
}

// list is the current set, sorted.
func (h *holdSet) list() HoldsDocument {
	h.mu.Lock()
	defer h.mu.Unlock()
	doc := HoldsDocument{SchemaVersion: model.SchemaVersion, Holds: []Hold{}}
	now := h.now()
	for _, x := range h.reserve {
		if x.active(now) {
			doc.Holds = append(doc.Holds, x)
		}
	}
	if now.Before(h.expires) {
		exp := h.expires
		doc.Expires = &exp
		for id, x := range h.holds {
			if _, ok := h.reserve[id]; !ok && x.active(now) {
				doc.Holds = append(doc.Holds, x)
			}
		}
	}
	sort.Slice(doc.Holds, func(i, j int) bool { return doc.Holds[i].Account < doc.Holds[j].Account })
	return doc
}

// holdHandlers serves GET and PUT /v1/holds; lifted is told the accounts a
// new set releases, so their waiting agents are checked at once.
func holdHandlers(srv *daemon.Server, h *holdSet, lifted func(id string)) {
	srv.Handle("GET /v1/holds", func(w http.ResponseWriter, r *http.Request) {
		daemon.WriteJSON(w, http.StatusOK, h.list())
	})
	srv.Handle("PUT /v1/holds", func(w http.ResponseWriter, r *http.Request) {
		var doc HoldsDocument
		if err := daemon.ReadJSON(r, &doc); err != nil {
			daemon.WriteError(w, err)
			return
		}
		for _, id := range h.replace(doc.Holds) {
			lifted(id)
		}
		daemon.WriteJSON(w, http.StatusOK, h.list())
	})
}
