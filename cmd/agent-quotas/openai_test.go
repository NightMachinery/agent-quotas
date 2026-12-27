package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/render"
)

// The balance goes through the credential endpoints, as a setting: kept in
// the state directory, shown as typed, never sent to the Keychain.
func TestOpenAIBalanceSetting(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/organization/costs" {
			w.WriteHeader(403)
			return
		}
		day := time.Now().UTC().Truncate(24 * time.Hour).Unix()
		fmt.Fprintf(w, `{"data":[{"start_time":%d,"results":[{"amount":{"value":1.5,"currency":"usd"}}]}],"has_more":false}`, day)
	}))
	t.Cleanup(api.Close)
	t.Setenv("AGENT_QUOTAS_STATE_DIR", t.TempDir())
	t.Setenv("OPENAI_ADMIN_KEY", "sk-admin-fakefakefake0001")
	cfg, err := config.Load(t.TempDir() + "/none.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenAI.BaseURL = api.URL
	d := daemon.New(cfg, []model.Reader{openAIReader(cfg)}, daemon.Options{StateDir: t.TempDir()})
	srv := daemon.NewServer(d)
	refreshed := 0
	store := &fakeKeychain{items: map[string]string{}}
	credentialsHandlers(srv, credentialDefs(cfg), store, func(ctx context.Context, name string) {
		refreshed++
		refreshSeats(d)(ctx, name)
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// A reading from just before the save must not be served after it.
	if err := d.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s, err := d.Get(context.Background(), "openai:api", true); err != nil || s.Credit != nil {
		t.Fatalf("before the save: %+v %v", s.Credit, err)
	}

	url := ts.URL + "/v1/credentials/openai-balance"
	status, out := call(t, "POST", url, `{"values":{"balance":"lots"}}`)
	if status != 422 || refreshed != 0 || !strings.Contains(out["error"].(string), "42.50") {
		t.Fatalf("bad amount: %d %v", status, out)
	}
	status, out = call(t, "POST", url, `{"values":{"balance":"$20"}}`)
	c, _ := out["credential"].(map[string]any)
	if status != 200 || refreshed != 1 || c["present"] != true || c["value"] != "$20.00" || len(store.items) != 0 {
		t.Fatalf("saved: %d %v, keychain %v", status, out, store.items)
	}
	// The seat shows it as soon as the save is answered.
	if s, err := d.Get(context.Background(), "openai:api", false); err != nil || s.Credit == nil || s.Credit.Remaining != 20 {
		t.Fatalf("after the save: %+v %v", s.Credit, err)
	}
	status, out = call(t, "DELETE", url, "")
	if status != 200 || out["credential"].(map[string]any)["present"] != false {
		t.Fatalf("removed: %d %v", status, out)
	}
}

// The Spend page's OpenAI tile: offered before a key is connected, then the
// credit; and agent-status draws it as a dial.
func TestOpenAISeat(t *testing.T) {
	seats := buildSpendSeats(nil)
	if len(seats) != 1 || seats[0].Name != openAISeat || fmt.Sprint(seats[0].Credentials) != "[openai-admin]" {
		t.Fatalf("not connected: %+v", seats)
	}
	at := 1000.0
	s := model.Snapshot{ID: "openai:api", Provider: model.OpenAI, Name: "api", Label: "OpenAI API", Verdict: model.Usable, FetchedAt: &at,
		Credit: &model.Credit{Currency: "USD", Total: 50, Used: 11.5, Remaining: 38.5},
		Native: json.RawMessage(`{"account":"api","label":"OpenAI API","_display_name":"OpenAI API","buckets":[],"_display_state":"usable",
		 "_display_source":"OpenAI's costs","_display_notes":[],"_display_credit":{"currency":"USD","total":50,"used":11.5,"remaining":38.5},
		 "entered":{"amount":50,"at":900}}`)}
	seats = buildSpendSeats([]model.Snapshot{s})
	if len(seats) != 1 || seats[0].Credit == nil || seats[0].Balance == nil || seats[0].Balance.Entered != 50 ||
		fmt.Sprint(seats[0].Credentials) != "[openai-admin openai-balance]" {
		t.Fatalf("connected: %+v", seats[0])
	}
	env := providerEnvelope(&config.Config{}, model.OpenAI, []model.Snapshot{s}, true, time.Now())
	for _, style := range []string{"radial", "bars"} {
		var b strings.Builder
		if err := render.RenderAgentStatus(&b, []render.Envelope{env}, render.Options{Columns: 80, Now: time.Now(), Style: style}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), "OpenAI") || !strings.Contains(b.String(), "38.50") {
			t.Errorf("%s:\n%s", style, b.String())
		}
	}
}

// Without a balance, the seat, the tile and both styles of agent-status still
// say what the month cost.
func TestOpenAISpendWithoutBalance(t *testing.T) {
	at := 1000.0
	s := model.Snapshot{ID: "openai:api", Provider: model.OpenAI, Name: "api", Label: "OpenAI API", Verdict: model.Unknown, FetchedAt: &at,
		Native: json.RawMessage(`{"account":"api","label":"OpenAI API","_display_name":"OpenAI API","buckets":[],"_display_state":"unknown",
		 "_display_source":"OpenAI's costs","_display_notes":[],"_display_connect":"openai-balance",
		 "_display_spend":{"currency":"USD","spent_today":0.5,"spent_week":1,"spent_month":3.1}}`)}
	seats := buildSpendSeats([]model.Snapshot{s})
	if len(seats) != 1 || seats[0].Credit != nil || seats[0].Spend == nil || *seats[0].Spend.SpentMonth != 3.1 {
		t.Fatalf("the tile: %+v", seats)
	}
	env := providerEnvelope(&config.Config{}, model.OpenAI, []model.Snapshot{s}, true, time.Now())
	for style, want := range map[string]string{"radial": "mo $3.10", "bars": "spent $0.50 today, $1.00 this week, $3.10 this month (UTC)"} {
		var b strings.Builder
		if err := render.RenderAgentStatus(&b, []render.Envelope{env}, render.Options{Columns: 100, Now: time.Now(), Style: style}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), want) {
			t.Errorf("%s lacks %q:\n%s", style, want, b.String())
		}
	}
}
