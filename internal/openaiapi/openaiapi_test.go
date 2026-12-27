package openaiapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/model"
)

const testKey = "sk-admin-fakefakefake0001"

type memStore map[string]string

func (m memStore) Get(_ context.Context, s string) (string, error) { return m[s], nil }
func (m memStore) Set(_ context.Context, s, v string) error        { m[s] = v; return nil }
func (m memStore) Delete(_ context.Context, s string) error        { delete(m, s); return nil }

// fakeOpenAI bills days[date], ten days a page so that paging shows, amounts
// alternately as numbers and strings. grants "" refuses the balance.
type fakeOpenAI struct {
	now        time.Time
	days       map[string]float64
	grants     string
	costStatus int
	grantCalls int
	paths      []string
}

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	refuse := func(status int, msg string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":%q}}`, msg)
	}
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		refuse(401, "Incorrect API key provided")
		return
	}
	switch r.URL.Path {
	case "/dashboard/billing/credit_grants":
		f.grantCalls++
		if f.grants == "" {
			refuse(403, "must be made with a session key")
			return
		}
		fmt.Fprint(w, f.grants)
	case "/organization/costs":
		if f.costStatus != 0 {
			refuse(f.costStatus, "missing scopes: api.usage.read")
			return
		}
		start, _ := strconv.ParseInt(r.URL.Query().Get("start_time"), 10, 64)
		if p := r.URL.Query().Get("page"); p != "" {
			start, _ = strconv.ParseInt(strings.TrimPrefix(p, "page_"), 10, 64)
		}
		var buckets []string
		t := time.Unix(start, 0).UTC()
		for ; len(buckets) < 10 && !t.After(f.now); t = t.AddDate(0, 0, 1) {
			results := ""
			if v, ok := f.days[t.Format(dayFormat)]; ok {
				val := strconv.FormatFloat(v, 'f', -1, 64)
				if t.Day()%2 == 0 {
					val = `"` + val + `"`
				}
				results = fmt.Sprintf(`{"object":"organization.costs.result","amount":{"value":%s,"currency":"usd"},"line_item":null}`, val)
			}
			buckets = append(buckets, fmt.Sprintf(`{"object":"bucket","start_time":%d,"end_time":%d,"results":[%s]}`,
				t.Unix(), t.AddDate(0, 0, 1).Unix(), results))
		}
		next, more := "null", !t.After(f.now)
		if more {
			next = fmt.Sprintf(`"page_%d"`, t.Unix())
		}
		fmt.Fprintf(w, `{"object":"page","data":[%s],"has_more":%v,"next_page":%s}`, strings.Join(buckets, ","), more, next)
	default:
		refuse(404, "no such path")
	}
}

func setup(t *testing.T, f *fakeOpenAI) *Reader {
	t.Helper()
	t.Setenv(KeyEnv, "")
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	cfg, err := config.Load(filepath.Join(t.TempDir(), "none.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenAI.BaseURL = ts.URL
	r := NewReader(cfg, ts.Client())
	r.store = memStore{cfg.OpenAI.AdminKeychain: testKey}
	r.path = filepath.Join(t.TempDir(), "openai-balance.json")
	return r
}

func read(t *testing.T, r *Reader, now time.Time) model.Snapshot {
	t.Helper()
	refs, err := r.Accounts(context.Background())
	if err != nil || len(refs) != 1 || refs[0].ID != "openai:api" {
		t.Fatalf("accounts: %v %v", refs, err)
	}
	s, err := r.Read(context.Background(), refs[0], model.ReadOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The entered balance goes down by what is billed after it was entered:
// not by the same day's earlier calls, nor by earlier days'.
func TestEnteredBalanceCountsDown(t *testing.T) {
	now := time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC) // a Wednesday
	f := &fakeOpenAI{now: now, days: map[string]float64{
		"2026-02-27": 100, "2026-03-01": 7, "2026-03-02": 2, "2026-03-04": 3}}
	r := setup(t, f)

	s := read(t, r, now)
	var n Native
	if err := json.Unmarshal(s.Native, &n); err != nil {
		t.Fatal(err)
	}
	if n.DisplaySpend == nil || !near(*n.DisplaySpend.SpentMonth, 12) || n.DisplayCredit != nil || n.DisplayConnect != ConnectBalance {
		t.Errorf("no spend while the balance is unknown: %+v", n)
	}
	if s.Credit != nil || s.Verdict != model.Unknown || n.Notice != NeedBalance {
		t.Fatalf("no balance entered: %+v, notice %q", s, n.Notice)
	}
	msg, err := r.EnterBalance(context.Background(), "$50", now)
	if err != nil || !strings.Contains(msg, "$50.00") {
		t.Fatalf("enter: %q %v", msg, err)
	}
	if st, err := os.Stat(r.path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", st, err)
	}
	s = read(t, r, now)
	if s.Credit == nil || !near(s.Credit.Remaining, 50) || !near(*s.Credit.SpentToday, 3) ||
		!near(*s.Credit.SpentWeek, 5) || !near(*s.Credit.SpentMonth, 12) || s.Verdict != model.Usable {
		t.Fatalf("just entered: %+v", s.Credit)
	}
	// Later that day, and days later.
	f.days["2026-03-04"] = 4.5
	f.days["2026-03-06"] = 10
	f.now = now.AddDate(0, 0, 3)
	s = read(t, r, f.now)
	if !near(s.Credit.Remaining, 38.5) || !near(s.Credit.Used, 11.5) || !near(s.Credit.Total, 50) {
		t.Fatalf("three days on: %+v", s.Credit)
	}
	// Into the next months the count still starts at the entry.
	f.days["2026-04-20"] = 1
	f.now = time.Date(2026, 5, 2, 1, 0, 0, 0, time.UTC)
	s = read(t, r, f.now)
	if !near(s.Credit.Remaining, 37.5) || !near(*s.Credit.SpentMonth, 0) {
		t.Fatalf("two months on: %+v, month %v", s.Credit, *s.Credit.SpentMonth)
	}
	// Used up says to enter a top-up; it is not a proven block.
	f.days["2026-05-01"] = 40
	s = read(t, r, f.now)
	if s.Verdict != model.Unknown || !near(s.Credit.Remaining, 0) || len(s.Notes) != 1 || !strings.Contains(s.Notes[0].Text, "topped up") {
		t.Fatalf("used up: %s %+v %v", s.Verdict, s.Credit, s.Notes)
	}
	if f.grantCalls != 1 {
		t.Errorf("a refused key asked for the balance %d times", f.grantCalls)
	}
	for _, p := range f.paths {
		if !strings.HasPrefix(p, "GET ") {
			t.Errorf("not read-only: %s", p)
		}
	}
	if strings.Contains(string(s.Native), testKey) {
		t.Error("the key is in the snapshot")
	}
}

// OpenAI's own balance wins over an entered one.
func TestExactBalance(t *testing.T) {
	now := time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC)
	f := &fakeOpenAI{now: now, days: map[string]float64{"2026-03-04": 1},
		grants: `{"object":"credit_summary","total_granted":60.0,"total_used":47.5,"total_available":12.5,"grants":{"data":[]}}`}
	r := setup(t, f)
	if err := SaveBalance(r.path, Balance{Amount: 99, At: model.Unix(now)}); err != nil {
		t.Fatal(err)
	}
	s := read(t, r, now)
	if s.Source != SourceGrants || !near(s.Credit.Remaining, 12.5) || !near(s.Credit.Total, 60) || s.Verdict != model.Usable {
		t.Fatalf("exact: %s %+v", s.Source, s.Credit)
	}
	f.grants = `{"total_granted":60,"total_used":60,"total_available":0}`
	if s = read(t, r, now); s.Verdict != model.Blocked {
		t.Errorf("nothing left: %s", s.Verdict)
	}
	// An answer of another shape is no balance of $0.
	f.grants = `{"object":"something_else"}`
	if s = read(t, r, now); s.Credit == nil || !near(s.Credit.Total, 99) {
		t.Errorf("another shape: %+v", s.Credit)
	}
}

func TestRefusals(t *testing.T) {
	now := time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC)
	f := &fakeOpenAI{now: now, costStatus: 403}
	r := setup(t, f)
	if s := read(t, r, now); s.Verdict != model.SignedOut || s.Error == nil || !strings.Contains(*s.Error, "admin key") {
		t.Errorf("403: %+v", s)
	}
	if _, err := r.CheckKey(context.Background(), testKey, now); err == nil {
		t.Error("a key without the costs passed the check")
	}
	f.costStatus = 500
	refs, _ := r.Accounts(context.Background())
	var up *model.UpstreamError
	if _, err := r.Read(context.Background(), refs[0], model.ReadOptions{}); !errors.As(err, &up) || up.Status != 500 {
		t.Errorf("500: %v", err)
	}
	if _, err := r.EnterBalance(context.Background(), "5", now); err == nil {
		t.Error("a balance was saved without the day's cost")
	}
	if b, _ := r.Balance(); b != nil {
		t.Errorf("saved %+v", b)
	}
	f.costStatus = 0
	if msg, err := r.CheckKey(context.Background(), testKey, now); err != nil || !strings.Contains(msg, "enter that once") {
		t.Errorf("check: %q %v", msg, err)
	}
	r.store = memStore{}
	if refs, err := r.Accounts(context.Background()); err != nil || len(refs) != 0 {
		t.Errorf("no key, but %v %v", refs, err)
	}
	if _, err := r.EnterBalance(context.Background(), "5", now); err == nil || !strings.Contains(err.Error(), "admin key first") {
		t.Errorf("balance without a key: %v", err)
	}
}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]float64{"42.5": 42.5, " $42.50 ": 42.5, "0": 0, "1,250.00": 1250, "12,345,678": -1, "42,50": -1,
		"": -1, "$": -1, "-3": -1, "1e3": -1, "NaN": -1, "7.": 7, ".5": -1, "1.2.3": -1, "abc": -1} {
		got, err := ParseAmount(in)
		if want < 0 {
			if err == nil {
				t.Errorf("%q accepted as %v", in, got)
			}
			continue
		}
		if err != nil || !near(got, want) {
			t.Errorf("%q: %v %v, want %v", in, got, err, want)
		}
	}
}
