package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/openaiapi"
	"github.com/NightMachinery/agent-quotas/internal/opencode"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// SpendSeat is one OpenCode seat in the spend document.
type SpendSeat struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Label   string        `json:"label"`
	Verdict string        `json:"verdict"`
	Credit  *model.Credit `json:"credit,omitempty"`
	// Spend is what the account cost while its balance is unknown.
	Spend *model.Spend `json:"spend,omitempty"`
	// Quota is a plan's fullest quota window (an Alibaba Token Plan's).
	Quota *SpendQuota `json:"quota,omitempty"`
	// Credentials names the optional keys that show more of this seat
	// (GET /v1/credentials), present or not.
	Credentials []string `json:"credentials,omitempty"`
	// Notice says why a connected key shows nothing more (an AccessKey on
	// an account with no Token Plan Team seat).
	Notice string `json:"notice,omitempty"`
	// Login names a sign-in that would show the seat's own usage
	// (opencode.LoginAlibabaCLI): the tile offers it.
	Login string `json:"login,omitempty"`
	// Balance says what the OpenAI seat's credit is counted from.
	Balance *SpendBalance `json:"balance,omitempty"`
}

// SpendBalance is where a credit comes from: OpenAI itself (Exact), or the
// balance the owner entered, less what was billed since.
type SpendBalance struct {
	Exact   bool    `json:"exact"`
	Entered float64 `json:"entered,omitempty"`
	At      float64 `json:"at,omitempty"`
}

// openAISeat names the OpenAI API's seat; it is not one of OpenCode's.
const openAISeat = "openai-api"

// SpendQuota is a seat's plan quota as its tile shows it.
type SpendQuota struct {
	Label       string   `json:"label"`
	UsedPercent float64  `json:"used_percent"`
	ResetsAt    *float64 `json:"resets_at,omitempty"`
	// Text is the exact reading when there is one ("N of M Credits used").
	Text   string `json:"text,omitempty"`
	Source string `json:"source"`
}

// SpendDocument is GET /v1/spend: what OpenCode's calls cost per local day,
// provider and model, from OpenCode's database, plus each seat's credit.
type SpendDocument struct {
	SchemaVersion int                 `json:"schema_version"`
	GeneratedAt   float64             `json:"generated_at"`
	Days          int                 `json:"days"`
	Since         string              `json:"since"` // first local day included
	Timezone      string              `json:"timezone"`
	Source        string              `json:"source"`
	Error         string              `json:"error,omitempty"`
	Rows          []opencode.SpendRow `json:"rows"`
	Seats         []SpendSeat         `json:"seats"`
	// Sources says where each provider's rows come from.
	Sources []SpendSource `json:"sources"`
}

// SpendSource is where one provider's rows come from: "opencode-db" (calls
// made through OpenCode on this machine, local days) or
// "openrouter-activity" (the whole OpenRouter account, UTC days, From to
// Through; later days from OpenCode's records).
type SpendSource struct {
	Provider string `json:"provider"`
	Source   string `json:"source"`
	From     string `json:"from,omitempty"`
	Through  string `json:"through,omitempty"`
	// Note says why the account-wide history is not used, when it is not.
	Note string `json:"note,omitempty"`
}

// activityCache keeps OpenRouter's activity for 15 minutes: it changes once
// a day.
var activityCache struct {
	sync.Mutex
	at   time.Time
	acts []opencode.ORActivity
	err  error
	none bool // no management key stored
}

func openRouterActivity(ctx context.Context, cfg *config.Config, now time.Time) (acts []opencode.ORActivity, none bool, err error) {
	activityCache.Lock()
	defer activityCache.Unlock()
	if !activityCache.at.IsZero() && now.Sub(activityCache.at) < 15*time.Minute {
		return activityCache.acts, activityCache.none, activityCache.err
	}
	key, kerr := opencode.ManagementKey(ctx, cfg, procx.Exec{})
	switch {
	case kerr != nil:
		acts, none, err = nil, false, kerr
	case key == "":
		acts, none, err = nil, true, nil
	default:
		api := opencode.OpenRouter{HTTP: &http.Client{Timeout: time.Duration(cfg.OpenCode.TimeoutS) * time.Second}}
		acts, err = api.Activity(ctx, key)
	}
	activityCache.at, activityCache.acts, activityCache.none, activityCache.err = now, acts, none, err
	return acts, none, err
}

// mergeActivity replaces the OpenRouter provider's rows on the completed UTC
// days that activity covers with the whole account's, keeping OpenCode's
// rows for later days (today) and for days before its window.
func mergeActivity(doc *SpendDocument, provider string, acts []opencode.ORActivity, now time.Time) {
	today := now.UTC().Format("2006-01-02")
	from := now.UTC().AddDate(0, 0, -opencode.ActivityDays).Format("2006-01-02")
	through := now.UTC().AddDate(0, 0, -1).Format("2006-01-02")
	kept := doc.Rows[:0:0]
	for _, r := range doc.Rows {
		if r.Provider == provider && r.Date >= from && r.Date < today {
			continue
		}
		kept = append(kept, r)
	}
	start := max(from, doc.Since)
	doc.Rows = append(kept, opencode.ActivityRows(acts, provider, start)...)
	sort.SliceStable(doc.Rows, func(i, j int) bool {
		a, b := doc.Rows[i], doc.Rows[j]
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})
	for i := range doc.Sources {
		if doc.Sources[i].Provider == provider {
			doc.Sources[i] = SpendSource{Provider: provider, Source: "openrouter-activity", From: start, Through: through}
		}
	}
}

const maxSpendDays = 120

func spendDays(raw string) (int, error) {
	if raw == "" {
		return 30, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxSpendDays {
		return 0, fmt.Errorf("%w: days must be 1..%d", daemon.ErrBadRequest, maxSpendDays)
	}
	return n, nil
}

// buildSpend reads the spend rows; snaps gives the seats' latest readings.
func buildSpend(ctx context.Context, cfg *config.Config, days int, snaps []model.Snapshot, now time.Time) SpendDocument {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -(days - 1))
	zone, _ := now.Zone()
	doc := SpendDocument{SchemaVersion: model.SchemaVersion, GeneratedAt: model.Unix(now), Days: days,
		Since: start.Format("2006-01-02"), Timezone: zone, Source: "opencode-db",
		Rows: []opencode.SpendRow{}, Seats: []SpendSeat{}}
	db := opencode.NewReader(cfg, procx.Exec{}, nil).DB()
	rows, err := db.Spend(ctx, start)
	if err != nil {
		doc.Error = err.Error()
	} else if rows != nil {
		doc.Rows = rows
	}
	doc.Seats = buildSpendSeats(snaps)
	provs, _ := opencode.Discover(cfg)
	doc.Sources = []SpendSource{}
	var openRouter string
	for _, p := range provs {
		doc.Sources = append(doc.Sources, SpendSource{Provider: p.ID, Source: "opencode-db"})
		if p.Kind == opencode.KindOpenRouter && openRouter == "" {
			openRouter = p.ID
		}
	}
	if openRouter == "" {
		return doc
	}
	acts, none, aerr := openRouterActivity(ctx, cfg, now)
	note := ""
	switch {
	case none:
		note = "no OpenRouter management key stored: calls through OpenCode only"
	case aerr != nil:
		note = "OpenRouter activity unreadable: " + aerr.Error()
	default:
		mergeActivity(&doc, openRouter, acts, now)
	}
	if note != "" {
		for i := range doc.Sources {
			if doc.Sources[i].Provider == openRouter {
				doc.Sources[i].Note = note
			}
		}
	}
	return doc
}

// spendHandler serves GET /v1/spend[?days=N] from the daemon, caching the
// database read for a minute per day count.
func spendHandler(cfg *config.Config, d *daemon.Daemon) http.HandlerFunc {
	type entry struct {
		at  time.Time
		doc SpendDocument
	}
	var mu sync.Mutex
	cache := map[int]entry{}
	return func(w http.ResponseWriter, r *http.Request) {
		days, err := spendDays(r.URL.Query().Get("days"))
		if err != nil {
			daemon.WriteError(w, err)
			return
		}
		now := time.Now()
		var ids []string
		for _, p := range []string{model.OpenCode, model.OpenAI} {
			got, _ := d.Resolve([]string{p})
			ids = append(ids, got...)
		}
		snaps, _ := d.GetMany(r.Context(), ids, false)
		mu.Lock()
		e, ok := cache[days]
		mu.Unlock()
		if !ok || now.Sub(e.at) > time.Minute {
			e = entry{at: now, doc: buildSpend(r.Context(), cfg, days, snaps, now)}
			mu.Lock()
			cache[days] = e
			mu.Unlock()
		} else {
			// Fresh seats on a cached read.
			fresh := buildSpendSeats(snaps)
			e.doc.Seats = fresh
			e.doc.GeneratedAt = model.Unix(now)
		}
		daemon.WriteJSON(w, http.StatusOK, e.doc)
	}
}

// openAISpendSeat is the OpenAI API's tile.
func openAISpendSeat(s model.Snapshot) SpendSeat {
	seat := SpendSeat{ID: s.ID, Name: openAISeat, Label: openaiapi.Label, Verdict: s.Verdict, Credit: s.Credit,
		Credentials: []string{openaiapi.ConnectKey}}
	var n openaiapi.Native
	if json.Unmarshal(s.Native, &n) == nil {
		seat.Notice, seat.Spend = n.Notice, n.DisplaySpend
		if n.Exact {
			seat.Balance = &SpendBalance{Exact: true}
		} else if n.Entered != nil {
			seat.Balance = &SpendBalance{Entered: n.Entered.Amount, At: n.Entered.At}
		}
	}
	switch {
	case s.Error != nil:
		seat.Notice = *s.Error
	case !n.Exact && s.Verdict != model.SignedOut && s.FetchedAt != nil:
		seat.Credentials = append(seat.Credentials, openaiapi.ConnectBalance)
	}
	return seat
}

func buildSpendSeats(snaps []model.Snapshot) []SpendSeat {
	out := []SpendSeat{}
	openAI := SpendSeat{ID: model.ID(model.OpenAI, openaiapi.AccountName), Name: openAISeat, Label: openaiapi.Label,
		Verdict: model.Unknown, Credentials: []string{openaiapi.ConnectKey}}
	for _, s := range snaps {
		if s.Provider == model.OpenAI {
			openAI = openAISpendSeat(s)
			continue
		}
		if s.Provider != model.OpenCode {
			continue
		}
		seat := SpendSeat{ID: s.ID, Name: s.Name, Label: s.Label, Verdict: s.Verdict, Credit: s.Credit}
		var n opencode.Native
		if json.Unmarshal(s.Native, &n) == nil {
			seat.Credentials, seat.Notice, seat.Login = n.Credentials, n.SeatNotice, n.Login
		}
		for _, w := range s.Windows {
			if !strings.HasPrefix(w.Key, "plan-") || w.UsedPercent == nil {
				continue
			}
			if seat.Quota == nil || *w.UsedPercent > seat.Quota.UsedPercent {
				seat.Quota = &SpendQuota{Label: w.Label, UsedPercent: *w.UsedPercent, ResetsAt: w.ResetsAt, Source: s.Source}
			}
		}
		if seat.Quota != nil {
			for _, note := range s.Notes {
				if strings.Contains(note.Text, " Credits used") {
					seat.Quota.Text = note.Text
				}
			}
		}
		out = append(out, seat)
	}
	return append(out, openAI)
}

// ---- spend ----

func cmdSpend(ctx context.Context, args []string) int {
	fs := newFlags("spend")
	rf := addReadFlags(fs)
	days := fs.Int("days", 14, "how many local days, today included (1.."+strconv.Itoa(maxSpendDays)+")")
	if _, err := parseInterspersed(fs, args); err != nil {
		return exitUsage
	}
	if *days < 1 || *days > maxSpendDays {
		fmt.Fprintf(os.Stderr, "agent-quotas spend: --days must be 1..%d\n", maxSpendDays)
		return exitUsage
	}
	var doc SpendDocument
	if *rf.direct {
		cfg, err := loadConfig()
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-quotas: config: %v\n", err)
			return exitFail
		}
		d, err := directDocument(ctx, cfg, []string{model.OpenCode, model.OpenAI}, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-quotas: %v\n", err)
		}
		doc = buildSpend(ctx, cfg, *days, d.Accounts, time.Now())
	} else if err := newClient(time.Minute).Do(ctx, http.MethodGet, "/v1/spend?days="+strconv.Itoa(*days), nil, &doc); err != nil {
		return clientErr(err)
	}
	if *rf.json {
		return printJSON(doc)
	}
	writeSpend(doc)
	return exitOK
}

// writeSpend prints one line per day and provider: cost, calls and tokens,
// then each seat's credit.
func writeSpend(doc SpendDocument) {
	type key struct{ date, provider string }
	sums := map[key]*opencode.SpendRow{}
	var keys []key
	for _, r := range doc.Rows {
		k := key{r.Date, r.Provider}
		s, ok := sums[k]
		if !ok {
			s = &opencode.SpendRow{Date: r.Date, Provider: r.Provider}
			sums[k] = s
			keys = append(keys, k)
		}
		s.Calls += r.Calls
		s.Cost += r.Cost
		s.Input += r.Input + r.CacheRead + r.CacheWrite
		s.Output += r.Output + r.Reasoning
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].date != keys[j].date {
			return keys[i].date < keys[j].date
		}
		return keys[i].provider < keys[j].provider
	})
	fmt.Printf("OpenCode spend since %s (%s), from OpenCode's database\n", doc.Since, doc.Timezone)
	for _, src := range doc.Sources {
		switch {
		case src.Source == "openrouter-activity":
			fmt.Printf("  %s: the whole account from OpenRouter's activity, UTC days %s to %s\n", src.Provider, src.From, src.Through)
		case src.Note != "":
			fmt.Printf("  %s: %s\n", src.Provider, src.Note)
		}
	}
	if doc.Error != "" {
		fmt.Printf("  error: %s\n", doc.Error)
	}
	for _, k := range keys {
		s := sums[k]
		fmt.Printf("  %s  %-24s $%8.2f  %5d calls  %s in  %s out\n", s.Date, clip(s.Provider, 24), s.Cost, s.Calls,
			tokens(s.Input), tokens(s.Output))
	}
	for _, s := range doc.Seats {
		if s.Credit != nil {
			fmt.Printf("%s: credit left $%.2f\n", s.Label, s.Credit.Remaining)
		} else if s.Spend != nil && s.Spend.SpentMonth != nil {
			fmt.Printf("%s: $%.2f spent this month (UTC); balance unknown\n", s.Label, *s.Spend.SpentMonth)
		}
	}
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}
