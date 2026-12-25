package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/creds"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
)

// fakeKeychain records writes; unsupported plays a host without one.
type fakeKeychain struct {
	items       map[string]string
	unsupported bool
}

func (f *fakeKeychain) Get(_ context.Context, s string) (string, error) {
	if f.unsupported {
		return "", creds.ErrUnsupported
	}
	return f.items[s], nil
}
func (f *fakeKeychain) Set(_ context.Context, s, v string) error {
	if f.unsupported {
		return creds.ErrUnsupported
	}
	f.items[s] = v
	return nil
}
func (f *fakeKeychain) Delete(_ context.Context, s string) error { delete(f.items, s); return nil }

func credServer(t *testing.T, store creds.Store, check func(map[string]string) (string, error)) (*httptest.Server, *int) {
	t.Helper()
	cfg, err := config.Load(t.TempDir() + "/none.json")
	if err != nil {
		t.Fatal(err)
	}
	defs := credentialDefs(cfg)
	for i := range defs {
		defs[i].Check = func(_ context.Context, v map[string]string) (string, error) { return check(v) }
	}
	refreshed := 0
	srv := daemon.NewServer(nil)
	credentialsHandlers(srv, defs, store, func(context.Context, string) { refreshed++ })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, &refreshed
}

func call(t *testing.T, method, url, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestCredentialsEndpoint(t *testing.T) {
	t.Setenv("OPENROUTER_MANAGEMENT_KEY", "")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "")
	store := &fakeKeychain{items: map[string]string{}}
	var checked []map[string]string
	ts, refreshed := credServer(t, store, func(v map[string]string) (string, error) {
		checked = append(checked, v)
		if v["key"] == "sk-or-v1-refusedkey" {
			return "", errors.New("OpenRouter answered 401: Invalid management key")
		}
		return "Works: read-only access.", nil
	})
	const key = "sk-or-v1-fakemanagement1234"

	status, out := call(t, "GET", ts.URL+"/v1/credentials", "")
	list := out["credentials"].([]any)
	if status != 200 || len(list) != 4 || list[0].(map[string]any)["present"] != false {
		t.Fatalf("list: %d %v", status, out)
	}

	// A key the provider refuses is never stored.
	status, out = call(t, "POST", ts.URL+"/v1/credentials/openrouter-management", `{"values":{"key":"sk-or-v1-refusedkey"}}`)
	if status != 422 || out["code"] != "check_failed" || len(store.items) != 0 || *refreshed != 0 ||
		!strings.Contains(out["error"].(string), "Invalid management key") {
		t.Fatalf("refused: %d %v %v", status, out, store.items)
	}
	// Not a key's shape: refused before any call.
	status, out = call(t, "POST", ts.URL+"/v1/credentials/openrouter-management", `{"values":{"key":"two words here"}}`)
	if status != 422 || out["code"] != "invalid_key" || len(checked) != 1 {
		t.Fatalf("shape: %d %v, %d checks", status, out, len(checked))
	}
	// A good key: checked, stored, the seats refreshed; only last 4 comes back.
	status, out = call(t, "POST", ts.URL+"/v1/credentials/openrouter-management", `{"values":{"key":" `+key+` "}}`)
	raw, _ := json.Marshal(out)
	if status != 200 || store.items["agent-quotas.openrouter-management"] != key || *refreshed != 1 ||
		strings.Contains(string(raw), key) || !strings.Contains(string(raw), `"last4":"…1234"`) {
		t.Fatalf("saved: %d %s %v", status, raw, store.items)
	}
	// Alibaba needs both halves.
	status, out = call(t, "POST", ts.URL+"/v1/credentials/alibaba-accesskey", `{"values":{"id":"LTAIfakeid0001"}}`)
	if status != 422 || out["code"] != "invalid_key" {
		t.Errorf("half a key: %d %v", status, out)
	}
	status, _ = call(t, "POST", ts.URL+"/v1/credentials/alibaba-accesskey",
		`{"values":{"id":"LTAIfakeid0001","secret":"fakeSecretValue0002"}}`)
	if status != 200 || store.items["agent-quotas.alibaba-access-key-id"] != "LTAIfakeid0001" ||
		store.items["agent-quotas.alibaba-access-key-secret"] != "fakeSecretValue0002" {
		t.Errorf("alibaba: %d %v", status, store.items)
	}
	// Remove deletes the items.
	status, out = call(t, "DELETE", ts.URL+"/v1/credentials/openrouter-management", "")
	if status != 200 || store.items["agent-quotas.openrouter-management"] != "" ||
		out["credential"].(map[string]any)["present"] != false || *refreshed != 3 {
		t.Errorf("remove: %d %v", status, out)
	}
	if status, _ = call(t, "POST", ts.URL+"/v1/credentials/nope", `{}`); status != 404 {
		t.Errorf("unknown: %d", status)
	}
	// An environment variable shows as such.
	t.Setenv("OPENROUTER_MANAGEMENT_KEY", "sk-or-v1-fromenvironment9")
	_, out = call(t, "GET", ts.URL+"/v1/credentials", "")
	if c := out["credentials"].([]any)[0].(map[string]any); c["source"] != "env" || c["last4"] != "…ent9" {
		t.Errorf("env: %v", c)
	}
}

func TestCredentialsWithoutKeychain(t *testing.T) {
	t.Setenv("OPENROUTER_MANAGEMENT_KEY", "")
	ts, _ := credServer(t, &fakeKeychain{unsupported: true}, func(map[string]string) (string, error) { return "ok", nil })
	status, out := call(t, "POST", ts.URL+"/v1/credentials/openrouter-management", `{"values":{"key":"sk-or-v1-fakemanagement1234"}}`)
	if status != 501 || out["code"] != "no_keychain" || !strings.Contains(out["error"].(string), "$OPENROUTER_MANAGEMENT_KEY") {
		t.Errorf("%d %v", status, out)
	}
}

// A valid Alibaba AccessKey on an account with no Token Plan Team seat (a
// Personal plan) is not "Works": the check says why, and nothing is saved.
func TestAlibabaCheckNoSeat(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Success":true,"Data":{"Items":[],"Total":0,"PageNo":1,"PageSize":50}}`))
	}))
	t.Cleanup(api.Close)
	cfg, err := config.Load(t.TempDir() + "/none.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenCode.AlibabaEndpoint = api.URL
	for _, d := range credentialDefs(cfg) {
		if d.Name != "alibaba-accesskey" {
			continue
		}
		msg, err := d.Check(context.Background(), map[string]string{"id": "LTAIfakefakefake", "secret": "fakesecretfakesecret"})
		if err == nil || strings.Contains(msg, "Works") ||
			!strings.Contains(err.Error(), "key is valid") || !strings.Contains(err.Error(), "Personal") {
			t.Fatalf("check on 0 seats: %q, %v", msg, err)
		}
		return
	}
	t.Fatal("no alibaba-accesskey credential")
}
