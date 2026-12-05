package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/alibaba"
	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/creds"
	"github.com/NightMachinery/agent-quotas/internal/daemon"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/opencode"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// A credential is a secret agent-quotas can use, made of one or more fields,
// each a Keychain item (or an environment variable on a host without one).
// The dashboard's Connect dialogs set them through these endpoints:
//
//	GET    /v1/credentials         every credential: present, where from, last 4
//	POST   /v1/credentials/{name}  {"values": {field: secret}}: check, then store
//	DELETE /v1/credentials/{name}  remove the Keychain items
//
// The socket is the owner's (0600). A secret is checked with one read-only
// call to its provider before it is stored, and never logged or echoed.

type credField struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Service string `json:"keychain_service"`
	Env     string `json:"env"`
}

type credDef struct {
	Name   string
	Label  string
	Fields []credField
	// Check makes one read-only call with the values; it returns what the
	// key can do, or the provider's refusal.
	Check func(ctx context.Context, values map[string]string) (string, error)
}

func credentialDefs(cfg *config.Config) []credDef {
	client := &http.Client{Timeout: 20 * time.Second}
	return []credDef{
		{
			Name: "openrouter-management", Label: "OpenRouter management key",
			Fields: []credField{{Key: "key", Label: "Management key", Service: cfg.OpenCode.OpenRouterManagementKeychain,
				Env: opencode.ManagementKeyEnv}},
			Check: func(ctx context.Context, v map[string]string) (string, error) {
				acts, err := opencode.OpenRouter{HTTP: client}.Activity(ctx, v["key"])
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Works: it reads the account's activity (%d rows in the last 30 days).", len(acts)), nil
			},
		},
		{
			Name: "alibaba-accesskey", Label: "Alibaba Cloud AccessKey",
			Fields: []credField{
				{Key: "id", Label: "AccessKey ID", Service: cfg.OpenCode.AlibabaAccessKeyIDKeychain, Env: alibaba.EnvAccessKeyID},
				{Key: "secret", Label: "AccessKey secret", Service: cfg.OpenCode.AlibabaAccessKeySecretKeychain, Env: alibaba.EnvAccessKeySecret},
			},
			Check: func(ctx context.Context, v map[string]string) (string, error) {
				c := alibaba.Client{HTTP: client, Endpoint: cfg.OpenCode.AlibabaEndpoint, KeyID: v["id"], Secret: v["secret"]}
				seats, err := c.SeatDetails(ctx)
				if err != nil {
					return "", err
				}
				if _, _, ok := alibaba.PickSeat(seats, cfg.OpenCode.AlibabaSeatID); !ok {
					// The key is valid but finds nothing to read: saying "Works"
					// would promise figures that never come.
					return "", errors.New(alibaba.NoSeatHelp(seats))
				}
				return fmt.Sprintf("Works: it reads the Token Plan (%s).", alibaba.Describe(seats)), nil
			},
		},
	}
}

// CredentialStatus is one credential in GET /v1/credentials.
type CredentialStatus struct {
	Name    string      `json:"name"`
	Label   string      `json:"label"`
	Present bool        `json:"present"`
	Source  string      `json:"source,omitempty"` // keychain or env
	Last4   string      `json:"last4,omitempty"`  // of the first field
	Fields  []credField `json:"fields"`
	// Keychain is false on a host without one: set Fields' Env instead.
	Keychain bool   `json:"keychain"`
	Error    string `json:"error,omitempty"`
}

func credentialStatus(ctx context.Context, store creds.Store, def credDef) CredentialStatus {
	st := CredentialStatus{Name: def.Name, Label: def.Label, Fields: def.Fields, Keychain: creds.Supported(), Present: true}
	for i, f := range def.Fields {
		v, src, err := creds.Lookup(ctx, store, f.Env, f.Service)
		if err != nil {
			st.Error = err.Error()
		}
		if v == "" {
			st.Present, st.Source, st.Last4 = false, "", ""
			break
		}
		if i == 0 {
			st.Source, st.Last4 = src, creds.Last4(v)
		}
	}
	return st
}

// credentialsHandlers registers the endpoints. refreshed runs after a change.
func credentialsHandlers(srv *daemon.Server, defs []credDef, store creds.Store, refreshed func()) {
	find := func(name string) (credDef, bool) {
		for _, d := range defs {
			if d.Name == name {
				return d, true
			}
		}
		return credDef{}, false
	}
	srv.Handle("GET /v1/credentials", func(w http.ResponseWriter, r *http.Request) {
		out := []CredentialStatus{}
		for _, d := range defs {
			out = append(out, credentialStatus(r.Context(), store, d))
		}
		daemon.WriteJSON(w, http.StatusOK, map[string]any{"schema_version": model.SchemaVersion, "credentials": out})
	})
	srv.Handle("POST /v1/credentials/{name}", func(w http.ResponseWriter, r *http.Request) {
		def, ok := find(r.PathValue("name"))
		if !ok {
			daemon.WriteJSON(w, http.StatusNotFound, daemon.ErrorBody{Error: "no such credential", Code: "unknown_credential"})
			return
		}
		var body struct {
			Values map[string]string `json:"values"`
		}
		if err := daemon.ReadJSON(r, &body); err != nil {
			daemon.WriteError(w, err)
			return
		}
		values := map[string]string{}
		for _, f := range def.Fields {
			v := strings.TrimSpace(body.Values[f.Key])
			if !creds.ValidSecret(v) {
				daemon.WriteJSON(w, http.StatusUnprocessableEntity, daemon.ErrorBody{
					Error: f.Label + " is missing or does not look like a key", Code: "invalid_key"})
				return
			}
			values[f.Key] = v
		}
		msg, err := def.Check(r.Context(), values)
		if err != nil {
			// The provider's refusal, never the key.
			daemon.WriteJSON(w, http.StatusUnprocessableEntity, daemon.ErrorBody{Error: "Not saved: " + err.Error(), Code: "check_failed"})
			return
		}
		for _, f := range def.Fields {
			if err := store.Set(r.Context(), f.Service, values[f.Key]); err != nil {
				code, status := "store_failed", http.StatusInternalServerError
				if errors.Is(err, creds.ErrUnsupported) {
					code, status = "no_keychain", http.StatusNotImplemented
					err = fmt.Errorf("this host has no Keychain: set $%s in agent-quotas' environment", f.Env)
				}
				daemon.WriteJSON(w, status, daemon.ErrorBody{Error: err.Error(), Code: code})
				return
			}
		}
		refreshed()
		daemon.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg,
			"credential": credentialStatus(r.Context(), store, def)})
	})
	srv.Handle("DELETE /v1/credentials/{name}", func(w http.ResponseWriter, r *http.Request) {
		def, ok := find(r.PathValue("name"))
		if !ok {
			daemon.WriteJSON(w, http.StatusNotFound, daemon.ErrorBody{Error: "no such credential", Code: "unknown_credential"})
			return
		}
		for _, f := range def.Fields {
			if err := store.Delete(r.Context(), f.Service); err != nil {
				daemon.WriteJSON(w, http.StatusInternalServerError, daemon.ErrorBody{Error: err.Error(), Code: "store_failed"})
				return
			}
		}
		refreshed()
		daemon.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "credential": credentialStatus(r.Context(), store, def)})
	})
}

// refreshOpenCode drops the cached activity and re-reads the OpenCode seats,
// so a new key shows at once.
func refreshOpenCode(d *daemon.Daemon) func() {
	return func() {
		activityCache.Lock()
		activityCache.at = time.Time{}
		activityCache.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if ids, err := d.Resolve([]string{model.OpenCode}); err == nil {
				_, _ = d.GetMany(ctx, ids, true)
			}
		}()
	}
}

func keychainStore() creds.Store { return creds.Keychain{Runner: procx.Exec{}} }
