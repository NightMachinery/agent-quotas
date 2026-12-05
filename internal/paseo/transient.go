package paseo

import (
	"context"
	"errors"
	"time"
)

// Transient resumes: a registered agent whose turn failed on a temporary
// provider error (see Transient) is resumed after a backoff, at most
// TransientCap times for one failure. A failure on the turn a resume started
// continues that count; a failure on a turn anything else started (the user,
// a parent, a child) starts a new one. The count lives in the registration
// file under "transient", so it survives daemon restarts. See
// docs/design.md, "Transient failures".

// TransientBackoff is how long after a transient failure each resume
// waits (from the failed turn's last activity, as Paseo recorded it): the first after one minute, the second after five, the
// third after fifteen.
var TransientBackoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// TransientCap is how many resumes one transient failure gets.
const TransientCap = 3

// transientMaxAge is how old a transient failure may be when the engine
// first sees it and still be resumed. An agent that has sat stopped for
// longer is left to its user: whatever it was doing may have moved on.
const transientMaxAge = 6 * time.Hour

// transientResumeSlack is how long after a resume was sent the agent's
// lastUserMessageAt may be and the turn still count as the one it started.
const transientResumeSlack = 120.0

// Status strings of the transient path.
const (
	StatusTransientWaiting = "temporary provider error; resume scheduled"
	StatusTransientSent    = "resumed after a temporary provider error"
	StatusTransientGaveUp  = "temporary provider error persisted after 3 resumes; left stopped"
	StatusTransientStale   = "temporary provider error too old to resume; left stopped"
	StatusTransientPing    = "keeper ping failed on a temporary error; not continued"
)

// TransientText is the prompt that resumes a turn that failed on a
// temporary provider error.
func TransientText(message string) string {
	if message == "" {
		return "Continue. (The last turn failed on a temporary provider error.)"
	}
	return "Continue. (The last turn failed on a temporary provider error: " + message + ".)"
}

func (e *Engine) transientEnabled() bool {
	return e.Config == nil || e.Config.Paseo.TransientResumesEnabled()
}

// transientFailure is the identity and short text of the agent's current
// turn when it failed on a temporary provider error, else "". It reads
// Paseo's lastError first (every provider; agy's only source), then the
// provider's own record of an idle agent's last turn.
func (e *Engine) transientFailure(status string, record, binding *Object, home string) (string, string, error) {
	if truthy(record.Value("archivedAt")) {
		return "", "", nil
	}
	stored, _ := record.String("lastStatus")
	if stored == "error" || stored == "closed" || status == "error" {
		if text, ok := record.String("lastError"); ok && Transient("", text) {
			return mustDigest([]any{"transient", text, record.Value("lastUserMessageAt"), record.Value("attentionTimestamp")}),
				shortError(text), nil
		}
		if status == "error" {
			return "", "", nil
		}
	}
	if status != "idle" && status != "closed" {
		return "", "", nil
	}
	id := identityOf(binding)
	var last *lastError
	var err error
	switch id.Agent {
	case "claude":
		last, err = claudeLastError(record, id.NativeHome, tailBytes)
	case "codex":
		last, err = codexLastError(record, id.NativeHome, tailBytes)
	case AgentOpenCode:
		session := openCodeSession(record)
		if session == "" {
			return "", "", nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		t, ok, qerr := e.openCodeDB(id).LastTurn(ctx, session)
		if qerr != nil || !ok || t.Outcome != "error" {
			return "", "", qerr
		}
		last = &lastError{kind: "", text: t.Message, session: session, id: t.ID}
	}
	if err != nil || last == nil || !Transient(last.kind, last.text) {
		return "", "", err
	}
	return mustDigest([]any{"transient", id.Agent, last.session, last.id, last.text}), shortError(last.text), nil
}

// failedAt is when the agent's failed turn ended, as far as the record
// tells, and never later than now; now when the record does not tell.
func failedAt(record *Object, now float64) float64 {
	for _, k := range []string{"lastActivityAt", "attentionTimestamp", "updatedAt"} {
		if at := parseTime(record.Value(k)); at > 0 {
			return min(at, now)
		}
	}
	return now
}

// resumedTurn reports whether the failed turn is the one the last transient
// resume started: no message reached the agent after it. Without a
// readable lastUserMessageAt it says yes, so the cap still holds.
func resumedTurn(tr, record *Object) bool {
	sent := epochOf(tr.Value("sent_at"))
	if sent <= 0 {
		return false
	}
	user := parseTime(record.Value("lastUserMessageAt"))
	return user <= 0 || user <= sent+transientResumeSlack
}

// transientTick handles a registration whose agent's turn failed on a
// temporary error (failure, message): it schedules, sends or gives up, and
// returns the status. It writes the registration itself only around a send.
func (e *Engine) transientTick(ctx context.Context, path string, state, snapshot, record, binding *Object,
	home, agentID, failure, message string) (string, error) {
	now := float64(e.now().UnixNano()) / 1e9
	tr, _ := state.Object("transient")
	if tr == nil || pyStr(tr.Value("failure")) != failure {
		resumes := 0
		if tr != nil && resumedTurn(tr, record) {
			resumes = resumesOf(tr)
		}
		at := failedAt(record, now)
		fresh := Obj("failure", failure, "message", message, "resumes", resumes, "failed_at", at)
		switch {
		case resumes == 0 && now-at > transientMaxAge.Seconds():
			fresh.Set("stale", true)
		case resumes < TransientCap:
			fresh.Set("next_at", at+TransientBackoff[resumes].Seconds())
		}
		tr = fresh
		state.Set("transient", tr)
	}
	resumes := resumesOf(tr)
	switch {
	case truthy(tr.Value("ping")):
		return StatusTransientPing, nil
	case truthy(tr.Value("stale")):
		return StatusTransientStale, nil
	case resumes >= TransientCap:
		tr.Delete("next_at")
		return StatusTransientGaveUp, nil
	case e.keeperTurnFailed(state, record, binding):
		tr.Set("ping", true)
		tr.Delete("next_at")
		return StatusTransientPing, nil
	}
	next := epochOf(tr.Value("next_at"))
	if now < next {
		state.Set("wake_at", next)
		return StatusTransientWaiting, nil
	}
	// Recheck: the user may have continued, archived or rebound the agent
	// since the snapshot.
	fresh, err := e.Paseo.Inspect(ctx, agentID, home)
	if err != nil {
		return "", err
	}
	current, err := e.stored(agentID, home)
	if err != nil {
		return "", err
	}
	changed := !equal(fresh.Value("Id"), agentID) || truthy(fresh.Value("Archived")) ||
		!equal(fresh.Value("Status"), snapshot.Value("Status")) || truthy(fresh.Value("PendingPermissions"))
	if !changed {
		fb, err := e.binding(fresh, home)
		if err != nil {
			return "", err
		}
		changed = !equal(fb, state.Value("binding"))
	}
	if !changed {
		status, _ := fresh.String("Status")
		again, _, err := e.transientFailure(status, current, binding, home)
		if err != nil {
			return "", err
		}
		changed = again != failure
	}
	if changed {
		return StatusChanged, nil
	}
	tr.Set("resumes", resumes+1)
	tr.Set("sent_at", now)
	// Until the resumed turn starts, the same failure stays visible; it may
	// be resumed again only after the next step of the backoff.
	tr.Delete("next_at")
	if resumes+1 < TransientCap {
		tr.Set("next_at", now+TransientBackoff[resumes+1].Seconds())
	}
	state.Set("status", StatusSending)
	if err := atomicWrite(path, state); err != nil {
		return "", err
	}
	behavior := ""
	if e.Config != nil {
		behavior = e.Config.Paseo.SendBehavior
	}
	if err := e.Paseo.Send(ctx, agentID, home, TransientText(message), SendBehavior(behavior, e.getenv)); err != nil {
		// As on the quota path: the send may have happened, so never repeat it.
		state.Set("enabled", false)
		state.Set("status", StatusUncertain)
		if werr := atomicWrite(path, state); werr != nil {
			return StatusUncertain, errors.Join(err, werr)
		}
		return StatusUncertain, err
	}
	return StatusTransientSent, nil
}

// transientSettled clears the transient count once the agent is idle with
// no failed turn: the resumed work went through, so a later failure is new.
func transientSettled(state *Object, status string) {
	if status == "idle" || status == "closed" {
		state.Delete("transient")
	}
}

// resumesOf is how many resumes a transient failure has had; the count is
// a json.Number when read from the file and an int when set in this tick.
func resumesOf(tr *Object) int { return int(epochOf(tr.Value("resumes"))) }
