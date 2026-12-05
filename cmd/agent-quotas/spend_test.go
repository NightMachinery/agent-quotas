package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/opencode"
)

// Fake figures only: no real balances or spend.
func TestMergeActivity(t *testing.T) {
	data, err := os.ReadFile("../../internal/opencode/testdata/activity.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/activity" || r.Header.Get("Authorization") != "Bearer mgmt-fake" {
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"code":403,"message":"Only management keys can perform this operation"}}`))
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	acts, err := opencode.OpenRouter{BaseURL: srv.URL}.Activity(context.Background(), "mgmt-fake")
	if err != nil || len(acts) != 3 {
		t.Fatalf("activity: %v %v", acts, err)
	}
	if _, err := (opencode.OpenRouter{BaseURL: srv.URL}).Activity(context.Background(), "sk-or-fake"); err == nil {
		t.Error("an inference key read activity")
	}

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	doc := SpendDocument{Since: "2026-11-01", Rows: []opencode.SpendRow{
		{Date: "2026-10-20", Provider: "openrouter", Model: "old", Cost: 9},                // before the window: kept
		{Date: "2026-12-03", Provider: "openrouter", Model: "z-ai/glm-5.4", Cost: 1},       // replaced
		{Date: "2026-12-03", Provider: "alibaba-model-studio", Model: "glm-5.4", Input: 7}, // other provider: kept
		{Date: "2026-12-05", Provider: "openrouter", Model: "z-ai/glm-5.4", Cost: 0.1},     // today: kept
	}, Sources: []SpendSource{{Provider: "alibaba-model-studio", Source: "opencode-db"}, {Provider: "openrouter", Source: "opencode-db"}}}
	mergeActivity(&doc, "openrouter", acts, now)
	var cost float64
	var glm *opencode.SpendRow
	for i, r := range doc.Rows {
		if r.Provider == "openrouter" {
			cost += r.Cost
		}
		if r.Date == "2026-12-03" && r.Model == "z-ai/glm-5.4" {
			glm = &doc.Rows[i]
		}
	}
	if len(doc.Rows) != 5 || cost < 11.59 || cost > 11.61 {
		t.Errorf("rows %d, openrouter cost %v: %+v", len(doc.Rows), cost, doc.Rows)
	}
	if glm == nil || glm.Calls != 15 || glm.Input != 1100 || glm.CacheRead != 400 || glm.Output != 300 || glm.Reasoning != 100 {
		t.Errorf("summed endpoints: %+v", glm)
	}
	if s := doc.Sources[1]; s.Source != "openrouter-activity" || s.From != "2026-11-05" || s.Through != "2026-12-04" {
		t.Errorf("source: %+v", s)
	}
	if doc.Sources[0].Source != "opencode-db" {
		t.Errorf("alibaba source: %+v", doc.Sources[0])
	}
}
