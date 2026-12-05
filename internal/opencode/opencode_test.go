package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// fakeSQL answers sqlite3 calls by what the query asks for.
type fakeSQL struct {
	turns, spend, last []byte
	queries            []string
}

func (f *fakeSQL) Run(_ context.Context, c procx.Cmd) (procx.Result, error) {
	q := c.Argv[len(c.Argv)-1]
	f.queries = append(f.queries, q)
	switch {
	case strings.Contains(q, "GROUP BY"):
		return procx.Result{Stdout: f.spend}, nil
	case strings.Contains(q, "session_id = '"):
		return procx.Result{Stdout: f.last}, nil
	}
	return procx.Result{Stdout: f.turns}, nil
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// setup makes an OpenCode config dir and data dir from the fixtures.
func setup(t *testing.T) (*config.Config, string) {
	t.Helper()
	root := t.TempDir()
	confDir, dataDir := filepath.Join(root, "conf"), filepath.Join(root, "data")
	for _, d := range []string{confDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile := filepath.Join(root, "alibaba-key")
	os.WriteFile(keyFile, []byte("sk-sp-fake-1111\n"), 0o600)
	conf := strings.ReplaceAll(string(fixture(t, "opencode.jsonc")), "KEYFILE", keyFile)
	os.WriteFile(filepath.Join(confDir, "opencode.jsonc"), []byte(conf), 0o600)
	os.WriteFile(filepath.Join(dataDir, "auth.json"), fixture(t, "auth.json"), 0o600)
	os.WriteFile(filepath.Join(dataDir, "opencode.db"), nil, 0o600)
	cfg := &config.Config{OpenCode: config.OpenCode{ConfigDir: confDir, DataDir: dataDir, LookbackDays: 40, Sqlite3: "sqlite3"}}
	return cfg, root
}

func TestDiscover(t *testing.T) {
	cfg, _ := setup(t)
	cfg.OpenCode.Providers = []config.OpenCodeProvider{
		{ID: "alibaba-model-studio", MonthlyReset: "2026-11-17T08:00:00Z"},
		{ID: "extra", Label: "Extra Plan"},
	}
	provs, err := Discover(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Provider{}
	for _, p := range provs {
		got[p.ID] = p
	}
	if len(got) != 3 {
		t.Fatalf("providers: %+v", provs)
	}
	a := got["alibaba-model-studio"]
	if a.Label != "Alibaba Cloud Token Plan" || a.Kind != KindTurns || a.MonthlyReset.IsZero() {
		t.Errorf("alibaba: %+v", a)
	}
	if !a.Probe || a.Package == "" || ProbeModelOf(a) != "deepseek-v4.1-flash" || len(a.Models) != 2 {
		t.Errorf("alibaba probe: %+v", a)
	}
	if o := got["openrouter"]; o.Label != "OpenRouter" || o.Kind != KindOpenRouter || o.Probe {
		t.Errorf("openrouter: %+v", o)
	}
	if got["extra"].Label != "Extra Plan" {
		t.Errorf("extra: %+v", got["extra"])
	}
	if key, err := a.APIKey(cfg); err != nil || key != "sk-sp-fake-1111" {
		t.Errorf("alibaba key from {file:}: %q %v", key, err)
	}
	if key, err := got["openrouter"].APIKey(cfg); err != nil || key != "sk-or-fake-0000" {
		t.Errorf("openrouter key from auth.json: %q %v", key, err)
	}

	off := false
	cfg.OpenCode.Providers = []config.OpenCodeProvider{{ID: "alibaba-model-studio", Probe: &off, ProbeModel: "glm-5.4"}}
	provs, _ = Discover(cfg)
	for _, p := range provs {
		if p.ID == "alibaba-model-studio" && (p.Probe || ProbeModelOf(p) != "glm-5.4") {
			t.Errorf("probe off by config: %+v", p)
		}
	}

	cfg.OpenCode.Providers = []config.OpenCodeProvider{{ID: "openrouter", Disabled: true}}
	provs, _ = Discover(cfg)
	for _, p := range provs {
		if p.ID == "openrouter" {
			t.Error("a disabled provider was listed")
		}
	}
}

func TestStripJSONC(t *testing.T) {
	in := `{"a": "x // y", /* c */ "b": [1, 2,], // t
"c": "\"/*q*/\"",}`
	var v map[string]any
	if err := json.Unmarshal(stripJSONC([]byte(in)), &v); err != nil {
		t.Fatalf("%v: %s", err, stripJSONC([]byte(in)))
	}
	if v["a"] != "x // y" || v["c"] != `"/*q*/"` || len(v["b"].([]any)) != 2 {
		t.Errorf("got %v", v)
	}
}

func TestLatestTurns(t *testing.T) {
	var rows []map[string]any
	if err := json.Unmarshal(fixture(t, "turns.json"), &rows); err != nil {
		t.Fatal(err)
	}
	var turns []Turn
	for _, r := range rows {
		turns = append(turns, turnOf(r))
	}
	if turns[0].Outcome != "error" || turns[5].Outcome != "error" {
		t.Errorf("an aborted turn and a rate limit are not quota evidence: %+v %+v", turns[0], turns[5])
	}
	latest := Latest(turns)
	or := latest["openrouter"]
	if or.ID != "msg_2" || or.Outcome != "quota" || or.LimitSource != "openrouter_credits" || or.Status != 402 {
		t.Errorf("openrouter: %+v", or)
	}
	if al := latest["alibaba-model-studio"]; al.ID != "msg_5" || al.Outcome != "quota" {
		t.Errorf("alibaba: %+v", al)
	}
}

func openRouterServer(t *testing.T, credits *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-or-fake-0000" {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":{"code":401,"message":"No auth credentials found"}}`))
			return
		}
		switch r.URL.Path {
		case "/api/v1/key":
			w.Write(fixture(t, "key.json"))
		case "/api/v1/credits":
			w.Write([]byte(*credits))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ref(name string) model.AccountRef {
	return model.AccountRef{ID: model.ID(model.OpenCode, name), Provider: model.OpenCode, Name: name}
}

func TestOpenRouterSeat(t *testing.T) {
	cfg, _ := setup(t)
	credits := string(fixture(t, "credits.json"))
	srv := openRouterServer(t, &credits)
	// No turns at all: the API decides.
	sql := &fakeSQL{turns: []byte("[]")}
	// The test server is not openrouter.ai, so point the default at it.
	r := NewReader(cfg, sql, &http.Client{Timeout: 5 * time.Second})
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	api := srv.URL + "/api/v1"
	r.discover = func() ([]Provider, error) {
		return []Provider{{ID: "openrouter", Label: "OpenRouter", Kind: KindOpenRouter, BaseURL: api}}, nil
	}
	r.openRouterURL = api
	s, err := r.Read(context.Background(), ref("openrouter"), model.ReadOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if s.Credit == nil || s.Credit.Remaining != 10 || s.Credit.Total != 40 || *s.Credit.SpentToday != 1.25 {
		t.Errorf("credit: %+v", s.Credit)
	}
	// The workspace budget is spent: blocked until its reset.
	if s.Verdict != model.Blocked || len(s.BlockedReasons) != 1 || s.BlockedUntil == nil ||
		*s.BlockedUntil != float64(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC).Unix()) {
		t.Errorf("verdict %s %v until %v", s.Verdict, s.BlockedReasons, s.BlockedUntil)
	}
	keys := map[string]model.Window{}
	for _, w := range s.Windows {
		keys[w.Key] = w
	}
	if w := keys["key-limit"]; *w.UsedPercent != 75 || w.Window != "weekly" ||
		*w.ResetsAt != float64(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()) {
		t.Errorf("key limit window: %+v", w)
	}
	// The share used of all credit ever bought is not a window: the credit
	// left and the spend are shown instead (Snapshot.Credit).
	if w, ok := keys["credits"]; ok {
		t.Errorf("credits window: %+v", w)
	}
	if s.Credit == nil || s.Credit.Remaining <= 0 {
		t.Errorf("credit: %+v", s.Credit)
	}
	if w := keys["free-daily"]; w.Scope != model.ScopeModel || *w.UsedPercent != 20 {
		t.Errorf("free window: %+v", w)
	}
	var n Native
	if err := json.Unmarshal(s.Native, &n); err != nil || n.State != "blocked" || len(n.Buckets) != 3 ||
		n.DisplayName != "OpenRouter" || n.DisplayCredit == nil || n.Tier != nil {
		t.Errorf("native: %s", s.Native)
	}
}

func TestOpenRouterQuotaFailureClearsOnTopUp(t *testing.T) {
	cfg, _ := setup(t)
	credits := `{"data":{"total_credits":40,"total_usage":39.99}}`
	srv := openRouterServer(t, &credits)
	sql := &fakeSQL{turns: fixture(t, "turns.json")}
	r := NewReader(cfg, sql, &http.Client{Timeout: 5 * time.Second})
	api := srv.URL + "/api/v1"
	r.discover = func() ([]Provider, error) {
		return []Provider{{ID: "openrouter", Label: "OpenRouter", Kind: KindOpenRouter}}, nil
	}
	r.openRouterURL = api
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	opts := model.ReadOptions{Now: func() time.Time { return now }}
	s, err := r.Read(context.Background(), ref("openrouter"), opts)
	if err != nil {
		t.Fatal(err)
	}
	// The budget blocks too; the failure must be one of the reasons.
	if s.Verdict != model.Blocked || !strings.Contains(strings.Join(s.BlockedReasons, ";"), "Out of quota since") {
		t.Fatalf("a quota failure with a positive balance blocks: %s %v", s.Verdict, s.BlockedReasons)
	}
	// Same balance on the next read: still blocked by the failure.
	opts.Previous = &s
	s2, _ := r.Read(context.Background(), ref("openrouter"), opts)
	if !strings.Contains(strings.Join(s2.BlockedReasons, ";"), "Out of quota since") {
		t.Errorf("failure dropped without a top-up: %v", s2.BlockedReasons)
	}
	// Credits bought: the failure no longer blocks.
	credits = `{"data":{"total_credits":60,"total_usage":39.99}}`
	opts.Previous = &s2
	s3, _ := r.Read(context.Background(), ref("openrouter"), opts)
	if strings.Contains(strings.Join(s3.BlockedReasons, ";"), "Out of quota since") {
		t.Errorf("failure kept after a top-up: %v", s3.BlockedReasons)
	}
}

func TestTurnsSeat(t *testing.T) {
	cfg, _ := setup(t)
	sql := &fakeSQL{turns: fixture(t, "turns.json")}
	r := NewReader(cfg, sql, nil)
	failedAt := time.Unix(1796475000, 0)
	read := func(now time.Time, reset time.Time) model.Snapshot {
		r.discover = func() ([]Provider, error) {
			return []Provider{{ID: "alibaba-model-studio", Label: "Token Plan", Kind: KindTurns, MonthlyReset: reset}}, nil
		}
		s, err := r.Read(context.Background(), ref("alibaba-model-studio"), model.ReadOptions{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := read(failedAt.Add(time.Hour), time.Time{})
	if s.Verdict != model.Blocked || s.BlockedUntil != nil || s.Source != SourceTurns {
		t.Errorf("no reset configured: %s until %v", s.Verdict, s.BlockedUntil)
	}
	anchor := time.Date(2026, 1, 20, 8, 0, 0, 0, time.UTC)
	s = read(failedAt.Add(time.Hour), anchor)
	wantUntil := float64(nextMonthly(anchor, failedAt).Unix())
	if s.Verdict != model.Blocked || s.BlockedUntil == nil || *s.BlockedUntil != wantUntil {
		t.Errorf("monthly reset: %s until %v want %v", s.Verdict, s.BlockedUntil, wantUntil)
	}
	s = read(time.Unix(int64(wantUntil)+60, 0), anchor)
	if s.Verdict != model.Usable {
		t.Errorf("after the reset: %s", s.Verdict)
	}
	sql.turns = []byte("[]")
	if s = read(failedAt, time.Time{}); s.Verdict != model.Unknown {
		t.Errorf("no turns: %s", s.Verdict)
	}
}

func TestLastTurnAndSpend(t *testing.T) {
	sql := &fakeSQL{
		last: []byte(`[{"type":"idle","outcome":"failed","id":"evt_9","session_id":"ses_A","t":1796470000600,
"etype":"provider.quota","estatus":402,"emsg":"requires more credits"},
{"type":"assistant","id":"msg_2","session_id":"ses_A","t":1796470000000,"etype":"provider.quota"}]`),
		spend: fixture(t, "spend.json"),
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "opencode.db"), nil, 0o600)
	db := DB{Path: filepath.Join(dir, "opencode.db"), Runner: sql}
	turn, ok, err := db.LastTurn(context.Background(), "ses_A")
	if err != nil || !ok || turn.Outcome != "quota" || turn.ID != "evt_9" {
		t.Errorf("last turn: %+v %v %v", turn, ok, err)
	}
	sql.last = []byte(`[{"type":"user","id":"u1"},{"type":"idle","outcome":"failed","etype":"provider.quota"}]`)
	if _, ok, _ := db.LastTurn(context.Background(), "ses_A"); ok {
		t.Error("a newer user message starts a new turn")
	}
	if _, _, err := db.LastTurn(context.Background(), "ses_A'; DROP TABLE x; --"); err == nil {
		t.Error("a bad session id reached SQL")
	}
	rows, err := db.Spend(context.Background(), time.Now())
	if err != nil || len(rows) != 2 || rows[0].Date != "2026-12-04" || rows[1].Cost != 1.5 || rows[1].CacheRead != 1000 {
		t.Errorf("spend: %+v %v", rows, err)
	}
}

func TestResets(t *testing.T) {
	sat := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC) // a Saturday
	for interval, want := range map[string]time.Time{
		"daily":   time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC),
		"weekly":  time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		"monthly": time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got, ok := nextReset(interval, sat); !ok || !got.Equal(want) {
			t.Errorf("%s: %v", interval, got)
		}
	}
	anchor := time.Date(2026, 1, 31, 8, 0, 0, 0, time.UTC)
	if got := nextMonthly(anchor, sat); !got.After(sat) || got.Sub(sat) > 32*24*time.Hour {
		t.Errorf("monthly: %v", got)
	}
	if id, ok := SeatOf("openrouter/~moonshotai/kimi-pro-latest"); !ok || id != "opencode:openrouter" {
		t.Errorf("seat: %s", id)
	}
	if _, ok := SeatOf("claude-opus-5-5"); ok {
		t.Error("a model without a prefix has no OpenCode seat")
	}
}
