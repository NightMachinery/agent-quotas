// Package resets keeps the unused limit resets the owner entered by hand,
// for providers whose usage data does not list them (Claude's, unless
// claude.limit_resets is on), and the log of resets used through
// agent-quotas.
package resets

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
)

// ErrNotFound: no entered reset with that id.
var ErrNotFound = errors.New("no such reset")

// EnteredPrefix starts the id of a reset entered by hand.
const EnteredPrefix = "manual-"

// Entry is one reset entered by hand.
type Entry struct {
	model.SavedReset
	Account string  `json:"account"`
	AddedAt float64 `json:"added_at"`
}

// Store is the entered resets, saved to one JSON file.
type Store struct {
	path string
	mu   sync.Mutex
	list []Entry
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Open loads the store at path; a missing file is an empty store.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(data, &s.list)
}

func (s *Store) now() float64 {
	if s.Now != nil {
		return model.Unix(s.Now())
	}
	return model.Unix(time.Now())
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.list, "", "  ")
	if err != nil {
		return err
	}
	return daemon.WriteFileAtomic(s.path, append(data, '\n'), 0o600)
}

// Add enters a reset for account. Entering one with the same expiry again
// returns the one already there.
func (s *Store) Add(account, title string, expiresAt float64) (Entry, error) {
	if expiresAt <= s.now() {
		return Entry{}, errors.New("that reset has already expired")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if e.Account == account && e.ExpiresAt != nil && *e.ExpiresAt == expiresAt && e.Title == title {
			return e, nil
		}
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return Entry{}, err
	}
	e := Entry{Account: account, AddedAt: s.now(),
		SavedReset: model.SavedReset{ID: EnteredPrefix + hex.EncodeToString(b), Title: title, ExpiresAt: &expiresAt}}
	s.list = append(s.list, e)
	return e, s.saveLocked()
}

// Remove drops the reset with this id.
func (s *Store) Remove(id string) (Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.list {
		if e.ID == id {
			s.list = append(s.list[:i:i], s.list[i+1:]...)
			return e, s.saveLocked()
		}
	}
	return Entry{}, ErrNotFound
}

// List is every unexpired entry, soonest to expire first.
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := []Entry{}
	for _, e := range s.list {
		if e.ExpiresAt != nil && *e.ExpiresAt > now {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return *out[i].ExpiresAt < *out[j].ExpiresAt })
	return out
}

// For is account's unexpired resets, soonest first. A nil store has none.
func (s *Store) For(account string) []model.SavedReset {
	if s == nil {
		return nil
	}
	var out []model.SavedReset
	for _, e := range s.List() {
		if e.Account == account {
			out = append(out, e.SavedReset)
		}
	}
	return out
}

// Observe compares two readings of an account and drops its soonest entered
// reset when the second shows one was used. It returns the dropped entry.
func (s *Store) Observe(prev, cur model.Snapshot) (Entry, bool) {
	if s == nil || !Used(prev, cur) {
		return Entry{}, false
	}
	mine := s.For(cur.ID)
	if len(mine) == 0 {
		return Entry{}, false
	}
	e, err := s.Remove(mine[0].ID)
	return e, err == nil
}

// Used reports whether a reset was spent between two readings: the weekly
// window emptied (to half or less, by at least 2 points) while its reset time
// stayed the same. A regular weekly reset moves that time; using a limit
// reset does not.
func Used(prev, cur model.Snapshot) bool {
	week := func(s model.Snapshot) (used, resetsAt float64, ok bool) {
		for _, w := range s.Windows {
			if w.Window == "weekly" && w.Scope == model.ScopeAccount && w.UsedPercent != nil && w.ResetsAt != nil {
				return *w.UsedPercent, *w.ResetsAt, true
			}
		}
		return 0, 0, false
	}
	u0, r0, ok0 := week(prev)
	u1, r1, ok1 := week(cur)
	return ok0 && ok1 && math.Abs(r0-r1) < 120 && u0-u1 >= 2 && u1 <= u0/2
}

// Use is one attempt to use a reset, as logged.
type Use struct {
	At      float64 `json:"at"`
	Account string  `json:"account"`
	Reset   string  `json:"reset"`
	By      string  `json:"by,omitempty"`
	Outcome string  `json:"outcome,omitempty"`
	Error   string  `json:"error,omitempty"`
}

// AppendUse adds a line to the JSONL log at path.
func AppendUse(path string, u Use) error {
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(data, '\n'))
	return errors.Join(werr, f.Close())
}
