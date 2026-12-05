package opencode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/alibaba"
	"github.com/NightMachinery/agent-quotas/internal/creds"
	"github.com/NightMachinery/agent-quotas/internal/model"
)

// SourceSeatAPI is the snapshot source of a Token Plan seat read from
// Model Studio's OpenAPI with an AccessKey: the exact Credits.
const SourceSeatAPI = "seat-api"

// errNoAccessKey means no Alibaba AccessKey is set: not an error to show.
var errNoAccessKey = errors.New("no Alibaba AccessKey")

// errNoSeat means the API answered but listed no seat with a Credits cycle.
var errNoSeat = errors.New("no Token Plan seat with Credits")

func (r *Reader) credStore() creds.Store {
	if r.store != nil {
		return r.store
	}
	return creds.Keychain{Runner: r.runner}
}

// AccessKey finds the Alibaba AccessKey: the environment, else the
// Keychain. Either half missing means none.
func (r *Reader) accessKey(ctx context.Context) (id, secret string, err error) {
	oc := r.cfg.OpenCode
	id, _, err = creds.Lookup(ctx, r.credStore(), alibaba.EnvAccessKeyID, oc.AlibabaAccessKeyIDKeychain)
	if err != nil || id == "" {
		return "", "", err
	}
	secret, _, err = creds.Lookup(ctx, r.credStore(), alibaba.EnvAccessKeySecret, oc.AlibabaAccessKeySecretKeychain)
	if err != nil || secret == "" {
		return "", "", err
	}
	return id, secret, nil
}

// readSeatCredits reads the plan's current Credits cycle.
func (r *Reader) readSeatCredits(ctx context.Context) (alibaba.Seat, alibaba.Equity, error) {
	id, secret, err := r.accessKey(ctx)
	if err != nil {
		return alibaba.Seat{}, alibaba.Equity{}, err
	}
	if id == "" {
		return alibaba.Seat{}, alibaba.Equity{}, errNoAccessKey
	}
	c := alibaba.Client{HTTP: r.http, Endpoint: r.cfg.OpenCode.AlibabaEndpoint, KeyID: id, Secret: secret}
	seats, err := c.SeatDetails(ctx)
	if err != nil {
		return alibaba.Seat{}, alibaba.Equity{}, err
	}
	seat, e, ok := alibaba.PickSeat(seats, r.cfg.OpenCode.AlibabaSeatID)
	if !ok {
		return alibaba.Seat{}, alibaba.Equity{}, errNoSeat
	}
	return seat, e, nil
}

// cycleName is a Credits cycle's window name: "monthly" for about a month.
func cycleName(e alibaba.Equity) string {
	days := (e.CycleEnd - e.CycleStart) / 86400000
	switch {
	case days >= 27 && days <= 32:
		return "monthly"
	case days >= 6.5 && days <= 7.5:
		return "weekly"
	case days > 0:
		return strconv.Itoa(int(math.Round(days))) + "-day"
	}
	return "current"
}

// applySeatCredits sets the verdict from the seat's Credits: blocked once
// none is left, until the cycle ends.
func applySeatCredits(snap *model.Snapshot, seat alibaba.Seat, e alibaba.Equity, now time.Time) {
	snap.Source = SourceSeatAPI
	snap.Verdict = model.Usable
	total, left := *e.Total, *e.Surplus
	used := 0.0
	if total > 0 {
		used = 100 * (total - left) / total
	}
	var reset *float64
	if e.CycleEnd > 0 {
		reset = fp(e.CycleEnd / 1000)
	}
	name := cycleName(e)
	w := model.Window{Key: "plan-credits", Family: "Token Plan", Window: name,
		Label: "Token Plan " + name + " Credits", Scope: model.ScopeAccount,
		UsedPercent: fp(clamp(used)), ResetsAt: reset, Blocking: left <= 0}
	snap.Windows = append(snap.Windows, w)
	if seat.Spec != "" {
		snap.Plan = model.S("Token Plan " + seat.Spec)
	}
	text := fmt.Sprintf("%s of %s Credits used", credits(total-left), credits(total))
	if reset != nil {
		text += "; renews " + when(time.Unix(int64(*reset), 0), now)
	}
	snap.Notes = append(snap.Notes, model.Note{Severity: model.Info, Text: text})
	if w.Blocking {
		snap.Verdict = model.Blocked
		snap.BlockedReasons = append(snap.BlockedReasons, "Token Plan Credits used up")
		snap.BlockedUntil = reset
	}
	if seat.Status != "" && seat.Status != "NORMAL" {
		snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning,
			Text: "Alibaba lists the seat as " + strings.ToLower(seat.Status)})
	}
}

// credits writes a Credits figure with thousands separators: "12,345".
func credits(f float64) string {
	s := strconv.FormatFloat(math.Round(f), 'f', 0, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
