package codex

// Using a saved reset ("Full reset" grant) through the app-server's own
// account/rateLimitResetCredit/consume. It cannot be undone, so a reset is
// used only by its id, and only when a reading in the same session lists it
// as available: never "the next one".

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// Outcomes of UseReset, as the app-server names them.
const (
	ResetDone      = "reset"           // the reset was spent and the limits are back
	ResetNothing   = "nothingToReset"  // no window to reset; the reset is kept
	ResetNoCredit  = "noCredit"        // the account has none
	ResetRedeemed  = "alreadyRedeemed" // this same attempt had already gone through
	consumeRequest = "account/rateLimitResetCredit/consume"
)

// ErrResetUnavailable: the account does not list that reset as available.
var ErrResetUnavailable = errors.New("this account has no unused reset with that id")

// ErrResetUnknown: the request was sent and no answer came, so the reset may
// or may not have been used.
var ErrResetUnknown = errors.New("no answer from Codex: the reset may or may not have been used")

// UseReset spends the reset creditID of ref's account. key names this
// attempt: a retry with the same key cannot spend a second reset.
func (r *Reader) UseReset(ctx context.Context, ref model.AccountRef, creditID, key string) (string, error) {
	if creditID == "" || key == "" {
		return "", errors.New("a reset id and an attempt key are required")
	}
	ref, err := r.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	authFile := ref.Extra[ExtraAuthFile]
	if !isRegular(authFile) {
		return "", fmt.Errorf("%s is signed out: %w", ref.ID, os.ErrNotExist)
	}
	src := authSource{Path: authFile, Label: ref.Extra[ExtraAlias], DisplayPath: homeRelative(authFile, r.home())}
	outcome := ""
	var useErr error
	_, err = r.gatherOnce(ctx, src, func(c Conn, rate *obj, deadline time.Time) error {
		outcome, useErr = consumeReset(c, rate, creditID, key, deadline)
		// A refusal still ends the session normally, so that a login it
		// refreshed is saved.
		return nil
	})
	if err != nil {
		return outcome, err
	}
	return outcome, useErr
}

func consumeReset(c Conn, rate *obj, creditID, key string, deadline time.Time) (string, error) {
	found := false
	for _, x := range getResetCredits(rate).availableCredits() {
		if id, ok := x.ID.(string); ok && id == creditID {
			found = true
		}
	}
	if !found {
		return "", ErrResetUnavailable
	}
	res, err := rpcRequest(c, consumeRequest, "4", deadline,
		newObj().Set("creditId", creditID).Set("idempotencyKey", key), true)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && se.timeout {
			return "", ErrResetUnknown
		}
		return "", err
	}
	outcome, _ := res.V("outcome").(string)
	switch outcome {
	case ResetDone, ResetNothing, ResetNoCredit, ResetRedeemed:
		return outcome, nil
	}
	return "", fmt.Errorf("%w (it said %q)", ErrResetUnknown, clipText(outcome, 60))
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// SavedResets are the unused resets a Codex account's native row lists.
func SavedResets(native []byte) []model.SavedReset {
	v, err := parseJSON(native)
	if err != nil {
		return nil
	}
	var out []model.SavedReset
	for _, c := range getResetCredits(v).availableCredits() {
		id, _ := c.ID.(string)
		title, _ := c.Title.(string)
		out = append(out, model.SavedReset{ID: id, Title: title, ExpiresAt: c.ExpiresAt})
	}
	return out
}
