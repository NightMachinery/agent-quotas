package claude

// Claude's one-time limit resets. The usage endpoint lists them, and a call
// of the organization spends one, as Claude Code's own /limit-reset does.
// Neither is documented, and both answer only callers that name themselves
// Claude Code, so all of this is off unless claude.limit_resets is on in the
// configuration. See docs/design.md, "Unused resets".

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// Outcomes of UseReset, as the endpoint names them.
const (
	ResetDone       = "reset"        // spent, and the limits are back
	ResetAlready    = "already_used" // this same attempt had already gone through
	ResetNotLimited = "not_limited"  // it works only at a limit; kept
	ResetCooldown   = "cooldown"     // too soon after the last one; kept
	ResetIneligible = "ineligible"   // not for this account now; kept
)

const (
	apiURL = "https://api.anthropic.com"
	// resetProgram is the endpoint's name for limit resets.
	resetProgram = "cedar_ember"
	resetQuery   = "?" + resetProgram + "=1"
	useTimeout   = 25 * time.Second
	// fallbackVersion is what this program names itself when no installed
	// Claude Code says its own version.
	fallbackVersion = "2.1.358"
)

var (
	grantRE   = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
	keyRE     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	orgRE     = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
)

// userAgent is what the usage endpoint is told. With limit resets on it is
// Claude Code's own, with the version installed here: an old one is refused.
func (r *Reader) userAgent() string {
	if !r.cfg.Claude.LimitResets {
		return r.cfg.Claude.UserAgent
	}
	version := fallbackVersion
	if p, err := os.Readlink(filepath.Join(r.Home, ".local/bin/claude")); err == nil && versionRE.MatchString(filepath.Base(p)) {
		version = filepath.Base(p)
	}
	return "claude-cli/" + version + " (external, cli)"
}

// whyNoResets is the endpoint's reason for listing no resets for an account,
// "" when it gives none.
func whyNoResets(payload *value) string {
	why, _ := payload.getPath(resetProgram, "ineligible_reason").str()
	return clipTitle(why)
}

// callerRefused are the reasons that are about this program, not the account.
var callerRefused = map[string]bool{"surface": true, "cli_version": true}

// limitResets reads the resets an answer lists. ok is false when it says
// nothing about them, also when it lists none for this caller.
func limitResets(payload *value, now float64, loc *time.Location) (list []model.SavedReset, ok bool) {
	block := payload.get(resetProgram)
	if !block.isObject() || !block.get("eligible").truthy() {
		return nil, false
	}
	grants := block.get("grants")
	if grants == nil || grants.kind != 'a' {
		return nil, false
	}
	for _, g := range grants.arr {
		if !g.isObject() {
			continue
		}
		id, _ := g.get("id").str()
		left := g.get("resets_left")
		if !grantRE.MatchString(id) || !left.isNumber() || left.float() < 1 {
			continue
		}
		ends := parseResetsAt(g.get("ends_at"), loc)
		if ends != nil && *ends <= now {
			continue
		}
		title, _ := g.get("label").str()
		if title = clipTitle(title); title == "" {
			title = "Limit reset"
		}
		if n := int(left.float()); n > 1 {
			title += fmt.Sprintf(" (%d left)", n)
		}
		list = append(list, model.SavedReset{ID: id, Title: title, ExpiresAt: ends, Clears: clears(g)})
	}
	return list, true
}

// clears says what a grant refills. The endpoint names the weekly window of
// the models that usage credits may extend (Fable) seven_day_overage_included,
// and with gives_back_weekly what they used leaves the weekly window of every
// model too. An unknown window makes the whole answer unknown.
func clears(grant *value) []string {
	list := grant.get("clears")
	if list == nil || list.kind != 'a' {
		return nil
	}
	var out []string
	scoped := false
	for _, x := range list.arr {
		switch name, _ := x.str(); name {
		case "five_hour":
			out = append(out, model.ClearsSession)
		case "seven_day":
			out = append(out, model.ClearsWeekly)
		case "seven_day_overage_included":
			out, scoped = append(out, model.ClearsScoped), true
		default:
			return nil
		}
	}
	if scoped && !slices.Contains(out, model.ClearsWeekly) && grant.get("gives_back_weekly").truthy() {
		out = append(out, model.ClearsScopedAll)
	}
	return out
}

func clipTitle(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		s = strings.TrimSpace(string(r[:119])) + "…"
	}
	return s
}

// UseReset spends the reset grantID of ref's account, for good. It goes ahead
// only if a fresh reading still lists that reset. key names this attempt: a
// retry with the same key cannot spend a second one.
func (r *Reader) UseReset(ctx context.Context, ref model.AccountRef, grantID, key string) (string, error) {
	if !r.cfg.Claude.LimitResets {
		return "", errors.New("Claude's resets are off here (claude.limit_resets in the configuration)")
	}
	if !grantRE.MatchString(grantID) {
		return "", model.ErrResetUnavailable
	}
	if !keyRE.MatchString(key) {
		return "", errors.New("an attempt key is required")
	}
	prof, ok := r.profile(strings.TrimPrefix(ref.ID, model.Claude+":"))
	if !ok {
		return "", fmt.Errorf("%w: %s", model.ErrUnknownAccount, ref.ID)
	}
	rr := r.forRead(model.ReadOptions{})
	tok, err := rr.getToken(ctx, prof.Name, prof.TokenEnv, rr.paths(prof.ConfigDir))
	if err != nil {
		return "", err
	}
	payload, err := rr.fetch(ctx, tok.token)
	if err != nil {
		return "", err
	}
	list, _ := limitResets(payload, model.Unix(rr.clock()), r.Location)
	found := false
	for _, x := range list {
		found = found || x.ID == grantID
	}
	if !found {
		return "", model.ErrResetUnavailable
	}
	var who struct {
		Organization struct {
			UUID string `json:"uuid"`
		} `json:"organization"`
	}
	status, err := rr.call(ctx, http.MethodGet, "/api/oauth/profile", tok.token, nil, &who)
	if err != nil || status != http.StatusOK || !orgRE.MatchString(who.Organization.UUID) {
		return "", errors.New("Anthropic did not say which organization the account belongs to; nothing was used")
	}
	var out struct {
		Result string `json:"result"`
	}
	status, err = rr.call(ctx, http.MethodPost, "/api/organizations/"+who.Organization.UUID+"/reset_rate_limits", tok.token,
		map[string]string{"program": resetProgram, "grant_id": grantID, "request_id": key}, &out)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", fmt.Errorf("Anthropic refused (HTTP %d); nothing was used", status)
	case err != nil || status != http.StatusOK:
		// The request went out, so it may have been carried out.
		return "", model.ErrResetUnknown
	}
	switch out.Result {
	case ResetDone, ResetAlready, ResetNotLimited, ResetCooldown, ResetIneligible:
		return out.Result, nil
	}
	return "", model.ErrResetUnknown
}

// call makes one request to the API and decodes its answer into out. The
// status is 0 when none came. The token never appears in an error.
func (r *Reader) call(ctx context.Context, method, path, token string, body, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, useTimeout)
	defer cancel()
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		in = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.API+path, in)
	if err != nil {
		return 0, err
	}
	r.identify(req, token)
	hc := *r.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return 0, stripURLError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.Unmarshal(data, out)
}
