// Package pause keeps the Paseo agents that are paused: stopped on purpose
// and left alone until a reset, a set time, or (for the quota reserve) until
// their account is clear again. While an agent is paused, nothing in
// agent-quotas sends it anything: the keeper neither pings nor compacts it,
// and auto-continue and error retries skip it. The daemon owns the store;
// the CLI and agent-desk go through its socket API.
package pause

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Why a pause was made.
const (
	WhyUser    = "user"    // someone pressed Pause until reset
	WhyReserve = "reserve" // the quota reserve stopped it
)

// How a pause ended.
const (
	EndResumed  = "resumed"  // its time came, or someone pressed Resume now: a resume prompt was sent
	EndReleased = "released" // unpaused without a prompt
	EndWoken    = "woken"    // it got a new turn from elsewhere (a message, a child's finish notice)
	EndGone     = "gone"     // archived or no longer listed
)

// Until says what ends a pause. Exactly one of its parts is set.
type Until struct {
	// Window: the reset of this usage window of the agent's account
	// ("weekly" or "5h"). ResetsAt is when that window was due to reset
	// when the pause began; a reset that comes sooner (the window's reset
	// time jumping later) ends the pause too.
	Window   string     `json:"window,omitempty"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	// UsedPercent is how full that window was when the pause began.
	UsedPercent *float64 `json:"used_percent,omitempty"`
	// At: a fixed time.
	At *time.Time `json:"at,omitempty"`
	// Clear: the account is below its quota reserve again (the reserve's
	// pauses).
	Clear bool `json:"clear,omitempty"`
}

// Valid reports whether exactly one way to end is set.
func (u Until) Valid() bool {
	n := 0
	if u.Window != "" {
		n++
	}
	if u.At != nil {
		n++
	}
	if u.Clear {
		n++
	}
	return n == 1 && (u.Window == "" || u.Window == "weekly" || u.Window == "5h")
}

// Reading is a usage window as it is read now.
type Reading struct {
	ResetsAt    *time.Time
	UsedPercent *float64
}

// earlyBy is how far a window's reset time must jump to count as a reset;
// providers report the same reset a little differently from read to read.
const earlyBy = 30 * time.Minute

func (u Until) length() time.Duration {
	if u.Window == "5h" {
		return 5 * time.Hour
	}
	return 7 * 24 * time.Hour
}

// ResetBetween reports whether u's window reset after the pause began at
// `at`, going by its reading w at now.
func (u Until) ResetBetween(at, now time.Time, w Reading) bool {
	// Every window resets within its own length.
	if !now.Before(at.Add(u.length())) {
		return true
	}
	if u.ResetsAt != nil && !now.Before(*u.ResetsAt) {
		return true
	}
	if w.ResetsAt == nil {
		return false
	}
	if u.ResetsAt == nil {
		// The reset time was not known at the start: the window read now
		// began after the pause.
		return w.ResetsAt.Add(-u.length()).After(at.Add(time.Minute))
	}
	// An unused window's reset time moves with the clock, so an early reset
	// must also have emptied the window.
	return w.ResetsAt.After(u.ResetsAt.Add(earlyBy)) &&
		u.UsedPercent != nil && w.UsedPercent != nil && *w.UsedPercent < *u.UsedPercent
}

// Pause is one paused agent.
type Pause struct {
	Agent string `json:"agent"`
	Home  string `json:"home,omitempty"`
	Title string `json:"title,omitempty"`
	Why   string `json:"why"`
	// Detail: the reserve's reason ("weekly 91%, reserve 10%"); free text.
	Detail  string    `json:"detail,omitempty"`
	SetBy   string    `json:"set_by,omitempty"`
	At      time.Time `json:"at"`
	Account string    `json:"account,omitempty"` // its seat when paused
	// Stopped: pausing interrupted a running turn.
	Stopped bool `json:"stopped,omitempty"`
	// KeepTurn: the turn that was running when the pause began may finish;
	// unset once it has.
	KeepTurn bool  `json:"keep_turn,omitempty"`
	Until    Until `json:"until"`
	// Waiting: its account is clear, but auto-continue is off for it, so
	// it waits for someone to resume it (the reserve's pauses).
	Waiting bool `json:"waiting,omitempty"`
}

// Ended is a pause that ended, kept a while so the desk can say how.
type Ended struct {
	Pause
	How     string    `json:"how"`
	EndedAt time.Time `json:"ended_at"`
}

// endedKeep is how many ended pauses the store remembers.
const endedKeep = 50

type file struct {
	Paused []Pause `json:"paused"`
	Ended  []Ended `json:"ended"`
}

// Store is the set of paused agents, saved to one JSON file.
type Store struct {
	path string
	mu   sync.Mutex
	f    file
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// ErrNotPaused: no pause for that agent.
var ErrNotPaused = errors.New("agent is not paused")

// Open loads the store at path; a missing file is an empty store.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &s.f); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Paused reports whether agent is paused. A nil store pauses nothing.
func (s *Store) Paused(agent string) bool {
	if s == nil {
		return false
	}
	_, ok := s.Get(agent)
	return ok
}

// Get is agent's pause.
func (s *Store) Get(agent string) (Pause, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.f.Paused {
		if p.Agent == agent {
			return p, true
		}
	}
	return Pause{}, false
}

// List is the paused agents, oldest first, and the recently ended pauses,
// newest first.
func (s *Store) List() ([]Pause, []Ended) {
	s.mu.Lock()
	defer s.mu.Unlock()
	paused := append([]Pause{}, s.f.Paused...)
	ended := append([]Ended{}, s.f.Ended...)
	sort.SliceStable(paused, func(i, j int) bool { return paused[i].At.Before(paused[j].At) })
	sort.SliceStable(ended, func(i, j int) bool { return ended[i].EndedAt.After(ended[j].EndedAt) })
	return paused, ended
}

// Put adds or replaces agent's pause.
func (s *Store) Put(p Pause) error {
	if p.Agent == "" || !p.Until.Valid() || (p.Why != WhyUser && p.Why != WhyReserve) {
		return errors.New("a pause needs an agent, why user or reserve, and one way to end")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.f.Paused {
		if s.f.Paused[i].Agent == p.Agent {
			s.f.Paused[i] = p
			return s.saveLocked()
		}
	}
	s.f.Paused = append(s.f.Paused, p)
	return s.saveLocked()
}

// Update changes agent's pause in place.
func (s *Store) Update(agent string, change func(*Pause)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.f.Paused {
		if s.f.Paused[i].Agent == agent {
			change(&s.f.Paused[i])
			return s.saveLocked()
		}
	}
	return ErrNotPaused
}

// End removes agent's pause, remembering how it ended.
func (s *Store) End(agent, how string) (Pause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.f.Paused {
		if p.Agent != agent {
			continue
		}
		s.f.Paused = append(s.f.Paused[:i], s.f.Paused[i+1:]...)
		s.f.Ended = append(s.f.Ended, Ended{Pause: p, How: how, EndedAt: s.now()})
		if n := len(s.f.Ended); n > endedKeep {
			s.f.Ended = s.f.Ended[n-endedKeep:]
		}
		return p, s.saveLocked()
	}
	return Pause{}, ErrNotPaused
}

// Forget drops every trace of agent, paused or ended (agent-desk forget).
func (s *Store) Forget(agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	paused := s.f.Paused[:0]
	for _, p := range s.f.Paused {
		if p.Agent != agent {
			paused = append(paused, p)
		}
	}
	ended := s.f.Ended[:0]
	for _, e := range s.f.Ended {
		if e.Agent != agent {
			ended = append(ended, e)
		}
	}
	s.f.Paused, s.f.Ended = paused, ended
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if s.f.Paused == nil {
		s.f.Paused = []Pause{}
	}
	if s.f.Ended == nil {
		s.f.Ended = []Ended{}
	}
	data, err := json.MarshalIndent(s.f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".pauses-*.json")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(data, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	return os.Rename(tmp.Name(), s.path)
}
