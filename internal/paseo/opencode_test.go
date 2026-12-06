package paseo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

type sqlRunner struct{ out string }

func (s sqlRunner) Run(context.Context, procx.Cmd) (procx.Result, error) {
	return procx.Result{Stdout: []byte(s.out)}, nil
}

func TestOpenCodeIdentityAndFailure(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "paseo")
	data := filepath.Join(root, "ocdata")
	os.MkdirAll(home, 0o700)
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "opencode.db"), nil, 0o600)
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"agents":{"providers":{
  "opencode":{"command":["/opt/harnesses/opencode-2.4.3/bin/opencode"],"shownModels":["openrouter/x"],"enabled":true},
  "oc-alt":{"extends":"opencode","label":"Alt","env":{"XDG_DATA_HOME":"`+root+`/alt"}}}}}`), 0o600)
	e := &Engine{UserHome: root, Config: &config.Config{OpenCode: config.OpenCode{DataDir: data}}}

	id, err := e.providerConfig(home, "opencode")
	if err != nil || id.Agent != AgentOpenCode || id.NativeHome != realpath(data) {
		t.Fatalf("opencode: %+v %v", id, err)
	}
	alt, err := e.providerConfig(home, "oc-alt")
	if err != nil || alt.Agent != AgentOpenCode || alt.NativeHome != realpath(filepath.Join(root, "alt", "opencode")) ||
		alt.ConfigHash == id.ConfigHash {
		t.Fatalf("oc-alt: %+v %v", alt, err)
	}
	// Changing the shown models does not change the binding.
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"agents":{"providers":{
  "opencode":{"command":["/opt/harnesses/opencode-2.4.3/bin/opencode"],"shownModels":["alibaba/y"]}}}}`), 0o600)
	again, _ := e.providerConfig(home, "opencode")
	if again.ConfigHash != id.ConfigHash {
		t.Error("shownModels changed the binding")
	}

	record := Obj("id", "a1", "provider", "opencode", "lastStatus", "idle",
		"persistence", Obj("provider", "opencode", "sessionId", "ses_abc123"))
	e.openCodeRunner = sqlRunner{`[{"type":"idle","outcome":"failed","id":"evt_1","session_id":"ses_abc123",
"etype":"provider.quota","estatus":429,"emsg":"Your token-plan quota has been exhausted."}]`}
	f1, err := e.failureOf(Obj("Status", "idle"), record, Obj("agent", AgentOpenCode, "native_home", data), home)
	if err != nil || f1 == "" {
		t.Fatalf("quota failure not seen: %q %v", f1, err)
	}
	// Paseo may mark the agent error, with the provider's wording in
	// lastError, which QuotaError does not match: the database still says.
	errored := Obj("id", "a1", "provider", "opencode", "lastStatus", "error",
		"lastError", "This request requires more credits, or fewer max_tokens.",
		"persistence", Obj("provider", "opencode", "sessionId", "ses_abc123"))
	e.openCodeRunner = sqlRunner{`[{"type":"assistant","id":"msg_1","session_id":"ses_abc123",
"etype":"provider.quota","estatus":402,"emsg":"This request requires more credits, or fewer max_tokens."}]`}
	if f, err := e.failureOf(Obj("Status", "error"), errored, Obj("agent", AgentOpenCode, "native_home", data), home); err != nil || f == "" {
		t.Fatalf("an OpenCode agent in error on a limit: %q %v", f, err)
	}
	e.openCodeRunner = sqlRunner{`[{"type":"idle","outcome":"succeeded","id":"evt_2","session_id":"ses_abc123"}]`}
	if f, _ := e.failureOf(Obj("Status", "idle"), record, Obj("agent", AgentOpenCode, "native_home", data), home); f != "" {
		t.Errorf("a successful turn is a failure: %q", f)
	}
	if k := seatModelKey("alibaba-model-studio/glm-5.4"); k != "alibaba-model-studio/" {
		t.Errorf("seat key: %q", k)
	}
	if k := seatModelKey("claude-opus-5-5"); k != "opus" {
		t.Errorf("claude seat key: %q", k)
	}
}
