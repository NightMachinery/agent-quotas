package openaiapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/creds"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

const (
	// AccountName is the one account: openai:api.
	AccountName = "api"
	// Label names the seat.
	Label = "OpenAI API"
	// KeyEnv is read before the Keychain.
	KeyEnv = "OPENAI_ADMIN_KEY"
	// ConnectKey and ConnectBalance are the /v1/credentials names of the
	// admin key and of the entered balance.
	ConnectKey     = "openai-admin"
	ConnectBalance = "openai-balance"
	// SourceGrants is OpenAI's own balance, SourceCosts the entered balance
	// less the billed costs.
	SourceGrants = "openai-credit-grants"
	SourceCosts  = "openai-costs"
)

// NeedBalance is said while no balance is known.
const NeedBalance = "OpenAI does not show the balance to a key. Enter it once, and agent-quotas takes off what OpenAI bills from then on."

// Reader serves openai:api while an admin key is stored.
type Reader struct {
	cfg   *config.Config
	api   Client
	store creds.Store
	path  string

	mu sync.Mutex
	// refused is the key credit_grants last refused, hashed: it is asked
	// once per key and process.
	refused [sha256.Size]byte
}

// NewReader builds the reader.
func NewReader(cfg *config.Config, client *http.Client) *Reader {
	return &Reader{cfg: cfg, api: Client{HTTP: client, BaseURL: cfg.OpenAI.BaseURL},
		store: creds.Keychain{Runner: procx.Exec{}}, path: BalancePath()}
}

// Key finds the admin key: $OPENAI_ADMIN_KEY, then the Keychain; "" when
// there is none.
func (r *Reader) Key(ctx context.Context) (string, error) {
	key, _, err := creds.Lookup(ctx, r.store, KeyEnv, r.cfg.OpenAI.AdminKeychain)
	return key, err
}

// Provider implements model.Reader.
func (r *Reader) Provider() string { return model.OpenAI }

// Accounts implements model.Reader: none until a key is connected.
func (r *Reader) Accounts(ctx context.Context) ([]model.AccountRef, error) {
	key, err := r.Key(ctx)
	if err != nil || key == "" {
		return nil, err
	}
	return []model.AccountRef{{ID: model.ID(model.OpenAI, AccountName), Provider: model.OpenAI, Name: AccountName}}, nil
}

// Entered describes the balance the credit is counted from.
type Entered struct {
	Amount float64 `json:"amount"`
	At     float64 `json:"at"`
}

// Native is the row agent-status draws (the shape of an Antigravity row).
type Native struct {
	Account       string        `json:"account"`
	Label         string        `json:"label"`
	DisplayName   string        `json:"_display_name"`
	DisplayCredit *model.Credit `json:"_display_credit,omitempty"`
	// DisplaySpend is the spend while no balance is known (no DisplayCredit).
	DisplaySpend *model.Spend `json:"_display_spend,omitempty"`
	// DisplayConnect names what would show more: the balance, to enter once.
	DisplayConnect string      `json:"_display_connect,omitempty"`
	Tier           *string     `json:"tier"`
	Email          *string     `json:"email"`
	Error          *string     `json:"error"`
	Buckets        []struct{}  `json:"buckets"`
	State          string      `json:"_display_state"`
	Source         string      `json:"_display_source"`
	Notes          [][2]string `json:"_display_notes"`
	Verdict        string      `json:"verdict"`
	// Entered is the balance typed in; nil when OpenAI gives the balance
	// itself or none was entered.
	Entered *Entered `json:"entered,omitempty"`
	// Exact is true when the balance is OpenAI's own.
	Exact bool `json:"exact,omitempty"`
	// Notice says why no credit shows.
	Notice string `json:"_seat_notice,omitempty"`
}

// Read implements model.Reader.
func (r *Reader) Read(ctx context.Context, ref model.AccountRef, opts model.ReadOptions) (model.Snapshot, error) {
	if ref.Name != AccountName {
		return model.Snapshot{}, fmt.Errorf("%w: %s", model.ErrUnknownAccount, ref.ID)
	}
	now := opts.Clock()
	at := model.Unix(now)
	snap := model.Snapshot{ID: ref.ID, Provider: model.OpenAI, Name: ref.Name, Label: Label, Verdict: model.Unknown,
		BlockedReasons: []string{}, Windows: []model.Window{}, Notes: []model.Note{}, FetchedAt: &at, Source: SourceCosts}
	var n Native
	key, err := r.Key(ctx)
	if err != nil {
		return model.Snapshot{}, err
	}
	if key == "" {
		snap.Verdict, snap.Error = model.SignedOut, model.S("no OpenAI admin key")
		snap.Native = nativeRow(snap, n)
		return snap, nil
	}
	entered, berr := LoadBalance(r.path)
	day := utcDay(now)
	week := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7)) // Monday
	month := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	since := month
	if week.Before(since) {
		since = week
	}
	if entered != nil {
		if t := utcDay(model.Time(entered.At)); t.Before(since) {
			since = t
		}
	}
	days, err := r.api.Costs(ctx, key, since)
	if err != nil {
		var h *HTTPError
		if errors.As(err, &h) && (h.Status == http.StatusUnauthorized || h.Status == http.StatusForbidden) {
			snap.Verdict, snap.Error = model.SignedOut, model.S(refusal(h))
			snap.Native = nativeRow(snap, n)
			return snap, nil
		}
		return model.Snapshot{}, err
	}
	from := func(t time.Time) *float64 {
		var sum float64
		for d, v := range days {
			if d >= t.Format(dayFormat) {
				sum += v
			}
		}
		return &sum
	}
	credit := &model.Credit{Currency: "USD", SpentToday: from(day), SpentWeek: from(week), SpentMonth: from(month)}
	grants, gerr := r.grants(ctx, key)
	switch {
	case gerr == nil:
		snap.Source, n.Exact = SourceGrants, true
		credit.Total, credit.Used, credit.Remaining = grants.Granted, grants.Used, grants.Available
		snap.Credit = credit
		if credit.Remaining > 0 {
			snap.Verdict = model.Usable
		} else {
			snap.Verdict, snap.BlockedReasons = model.Blocked, []string{"credit used up"}
		}
	case entered != nil:
		n.Entered = &Entered{Amount: entered.Amount, At: entered.At}
		credit.Total = entered.Amount
		credit.Used = entered.spentSince(days)
		credit.Remaining = max(0, credit.Total-credit.Used)
		snap.Credit = credit
		if credit.Remaining > 0 {
			snap.Verdict = model.Usable
			snap.Notes = append(snap.Notes, model.Note{Severity: model.Info, Text: fmt.Sprintf(
				"Counted from the $%.2f entered on %s, less what OpenAI billed since; enter it again after a top-up",
				entered.Amount, model.Time(entered.At).Local().Format("2 Jan"))})
		} else {
			// A top-up is not reported either, so this is no proof of a block.
			snap.Notes = append(snap.Notes, model.Note{Severity: model.Warning, Text: fmt.Sprintf(
				"The $%.2f entered on %s is used up: if you topped up since, enter the new balance",
				entered.Amount, model.Time(entered.At).Local().Format("2 Jan"))})
		}
	default:
		n.Notice = NeedBalance
		if berr != nil {
			n.Notice = "The saved balance is unreadable: enter it again."
		}
		n.DisplaySpend = &model.Spend{Currency: credit.Currency, SpentToday: credit.SpentToday,
			SpentWeek: credit.SpentWeek, SpentMonth: credit.SpentMonth}
		n.DisplayConnect = ConnectBalance
	}
	snap.Native = nativeRow(snap, n)
	if n.DisplaySpend != nil { // the row says both by itself
		snap.Notes = append(snap.Notes,
			model.Note{Severity: model.Info, Text: fmt.Sprintf("Spent $%.2f this month (UTC)", *credit.SpentMonth)},
			model.Note{Severity: model.Warning, Text: "Balance unknown: enter it once on agent-desk's Spend page"})
	}
	return snap, nil
}

// grants asks for the exact balance, once per key once refused.
func (r *Reader) grants(ctx context.Context, key string) (Grants, error) {
	sum := sha256.Sum256([]byte(key))
	r.mu.Lock()
	refused := r.refused == sum
	r.mu.Unlock()
	if refused {
		return Grants{}, ErrNoGrants
	}
	g, err := r.api.CreditGrants(ctx, key)
	if errors.Is(err, ErrNoGrants) {
		r.mu.Lock()
		r.refused = sum
		r.mu.Unlock()
	}
	return g, err
}

func refusal(h *HTTPError) string {
	if h.Status == http.StatusForbidden {
		return "OpenAI refuses this key the costs: it must be an admin key that may read usage (" + h.Msg + ")"
	}
	return "OpenAI rejected the key: " + h.Msg
}

// CheckKey makes the read a stored key is for and says what it gives.
func (r *Reader) CheckKey(ctx context.Context, key string, now time.Time) (string, error) {
	days, err := r.api.Costs(ctx, key, now.AddDate(0, 0, -30))
	if err != nil {
		var h *HTTPError
		if errors.As(err, &h) && (h.Status == http.StatusUnauthorized || h.Status == http.StatusForbidden) {
			return "", errors.New(refusal(h))
		}
		return "", err
	}
	var sum float64
	for _, v := range days {
		sum += v
	}
	msg := fmt.Sprintf("Works: OpenAI billed $%.2f in the last 30 days.", sum)
	if g, err := r.api.CreditGrants(ctx, key); err == nil {
		return fmt.Sprintf("%s It also gives the balance: $%.2f left.", msg, g.Available), nil
	}
	if b, _ := LoadBalance(r.path); b != nil {
		return msg, nil
	}
	return msg + " It does not give the balance: enter that once, on the tile.", nil
}

// EnterBalance stores the balance the owner read just now.
func (r *Reader) EnterBalance(ctx context.Context, text string, now time.Time) (string, error) {
	v, err := ParseAmount(text)
	if err != nil {
		return "", err
	}
	key, err := r.Key(ctx)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", errors.New("connect an OpenAI admin key first: without it, nothing can be taken off the balance")
	}
	days, err := r.api.Costs(ctx, key, now)
	if err != nil {
		return "", err
	}
	if err := SaveBalance(r.path, Balance{Amount: v, At: model.Unix(now), DaySpent: days[utcDay(now).Format(dayFormat)]}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Saved: $%.2f, less what OpenAI bills from now on.", v), nil
}

// ForgetBalance removes the entered balance.
func (r *Reader) ForgetBalance() error { return RemoveBalance(r.path) }

// Balance is the entered balance, nil when there is none.
func (r *Reader) Balance() (*Balance, error) { return LoadBalance(r.path) }

func nativeRow(s model.Snapshot, n Native) json.RawMessage {
	n.Account, n.Label, n.DisplayName, n.Verdict = s.Name, s.Label, s.Label, s.Verdict
	n.Error, n.DisplayCredit, n.Buckets, n.Notes = s.Error, s.Credit, []struct{}{}, [][2]string{}
	n.State = map[string]string{model.Usable: "usable", model.Blocked: "blocked", model.Unknown: "unknown",
		model.SignedOut: "unavailable"}[s.Verdict]
	n.Source = map[string]string{SourceGrants: "OpenAI's balance", SourceCosts: "OpenAI's costs"}[s.Source]
	for _, r := range s.BlockedReasons {
		n.Notes = append(n.Notes, [2]string{model.Alarm, r})
	}
	for _, note := range s.Notes {
		n.Notes = append(n.Notes, [2]string{note.Severity, note.Text})
	}
	data, _ := json.Marshal(n)
	return data
}
