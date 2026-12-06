package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

type mapStore map[string]string

func (m mapStore) Get(_ context.Context, s string) (string, error) { return m[s], nil }
func (m mapStore) Set(_ context.Context, s, v string) error        { m[s] = v; return nil }
func (m mapStore) Delete(_ context.Context, s string) error        { delete(m, s); return nil }

// TestTokenPlanSeatReadsCredits: with an AccessKey, the seat API's exact
// Credits outrank bl and the turns; without one, the card asks to connect.
func TestTokenPlanSeatReadsCredits(t *testing.T) {
	surplus := 40.0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "ACS3-HMAC-SHA256 Credential=LTAIfake,") {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		json.NewEncoder(w).Encode(map[string]any{"Success": true, "Data": map[string]any{"Total": 1, "Items": []any{
			map[string]any{"SeatId": "seat_1", "SpecType": "pro", "Status": "NORMAL", "EquityList": []any{
				map[string]any{"EquityType": "CREDITS", "CycleStartTime": 1796000000000.0, "CycleEndTime": 1798592000000.0,
					"CycleTotalValue": 100, "CycleSurplusValue": surplus}}}}}})
	}))
	defer srv.Close()

	cfg, _ := setup(t)
	cfg.OpenCode.BlBinary = "bl"
	cfg.OpenCode.AlibabaEndpoint = srv.URL
	cfg.OpenCode.AlibabaAccessKeyIDKeychain = "aq.id"
	cfg.OpenCode.AlibabaAccessKeySecretKeychain = "aq.secret"
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "")
	db := &fakeSQL{turns: fixture(t, "turns.json")}
	bl := &blRunner{db: db, out: `{"per1MonthPercentage":0.9,"per1MonthResetTime":1798761600000,"hasQuotaData":true}`}
	r := NewReader(cfg, bl, nil)
	r.lookPathFn = func(string) (string, error) { return "/opt/bin/bl", nil }
	store := mapStore{"aq.id": "LTAIfake", "aq.secret": "fake-secret-value"}
	r.store = store
	r.discover = func() ([]Provider, error) {
		return []Provider{{ID: "alibaba-model-studio", Label: "Token Plan", Kind: KindTurns,
			BaseURL: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"}}, nil
	}
	read := func() (model.Snapshot, Native) {
		s, err := r.Read(context.Background(), ref("alibaba-model-studio"),
			model.ReadOptions{Now: func() time.Time { return time.Unix(1797000000, 0) }})
		if err != nil {
			t.Fatal(err)
		}
		var n Native
		json.Unmarshal(s.Native, &n)
		return s, n
	}
	s, n := read()
	if s.Source != SourceSeatAPI || s.Verdict != model.Usable || len(s.Windows) != 1 || *s.Windows[0].UsedPercent != 60 ||
		s.Windows[0].Window != "monthly" || *s.Windows[0].ResetsAt != 1798592000 || bl.called != 0 {
		t.Fatalf("seat credits: %s %s %+v, bl %d", s.Source, s.Verdict, s.Windows, bl.called)
	}
	if !strings.HasPrefix(s.Notes[0].Text, "60 of 100 Credits used; renews ") || n.Source != "Alibaba API" || n.Connect != "" {
		t.Errorf("notes %+v, source %q, connect %q", s.Notes, n.Source, n.Connect)
	}
	surplus = 0
	if s, _ = read(); s.Verdict != model.Blocked || s.BlockedUntil == nil || *s.BlockedUntil != 1798592000 {
		t.Errorf("used up: %s until %v", s.Verdict, s.BlockedUntil)
	}
	// No AccessKey: bl's reading, and no key suggested (it reads Team
	// seats only, and bl already shows the usage).
	delete(store, "aq.secret")
	if s, n = read(); s.Source != SourcePlanUsage || n.Connect != "" {
		t.Errorf("no key: %s, connect %q", s.Source, n.Connect)
	}
	if credits(1234567) != "1,234,567" || credits(999) != "999" {
		t.Errorf("credits %s %s", credits(1234567), credits(999))
	}
}
