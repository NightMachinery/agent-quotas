package paseo

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/opencode"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// AgentOpenCode is the Identity.Agent of OpenCode providers. One OpenCode
// agent can use several seats (its model's provider prefix picks one, and
// the model can be switched mid-session), so the identity names no seat:
// the profile is "opencode", the native home OpenCode's data directory, and
// the seat is resolved from the model at each check.
//
// OpenCode 2 records a turn that failed on a limit in its own database (an
// idle record with outcome "failed" and error type provider.quota, ...);
// Paseo keeps lastError empty and the agent idle, so the failure is read
// from that database by the session id Paseo persisted.
const AgentOpenCode = "opencode"

// openCodeIdentity resolves a provider whose extends chain or command
// reaches OpenCode; ok is false otherwise.
func (e *Engine) openCodeIdentity(home string, provider any) (Identity, bool, error) {
	provs, err := providers(home)
	if err != nil {
		return Identity{}, false, err
	}
	result, env := NewObject(), NewObject()
	seen := map[string]bool{}
	current := provider
	isOpenCode := false
	commandName := ""
	for {
		name, ok := current.(string)
		if !ok || seen[name] {
			break
		}
		if name == "opencode" {
			isOpenCode = true
		}
		entry, isObj := provs.Object(name)
		if !isObj {
			break
		}
		seen[name] = true
		entryEnv, err := envOf(entry)
		if err != nil {
			return Identity{}, false, err
		}
		if argv, ok := entry.Value("command").([]any); commandName == "" && ok && len(argv) > 0 {
			commandName = pathName(pyStr(argv[0]))
		}
		mergeUnder(result, entry, "label", "extends", "env", "shownModels", "enabled")
		mergeUnder(env, entryEnv)
		current = entry.Value("extends")
	}
	if !isOpenCode && !strings.HasPrefix(commandName, "opencode") {
		return Identity{}, false, nil
	}
	result.Set("env", env)
	result.Set("agent", AgentOpenCode)
	hash, err := Digest(result)
	if err != nil {
		return Identity{}, false, err
	}
	return Identity{Agent: AgentOpenCode, Profile: AgentOpenCode, NativeHome: e.openCodeDataDir(env), ConfigHash: hash}, true, nil
}

// openCodeDataDir is where the provider's OpenCode keeps opencode.db: under
// its XDG_DATA_HOME when the provider sets one, else agent-quotas' own
// opencode.data_dir (default ~/.local/share/opencode).
func (e *Engine) openCodeDataDir(env *Object) string {
	if v, ok := env.String("XDG_DATA_HOME"); ok && v != "" {
		return realpath(filepath.Join(expandUser(v, e.userHome()), "opencode"))
	}
	cfg := e.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	return realpath(opencode.DataDir(cfg))
}

// openCodeDB is the database of an OpenCode identity.
func (e *Engine) openCodeDB(id Identity) opencode.DB {
	db := opencode.DB{Path: opencode.DBPath(id.NativeHome), Runner: procx.Exec{}, Timeout: 20 * time.Second}
	if e.Config != nil {
		db.Sqlite3 = e.Config.OpenCode.Sqlite3
	}
	if e.openCodeRunner != nil {
		db.Runner = e.openCodeRunner
	}
	return db
}

// openCodeSession is the OpenCode session id Paseo persisted for the agent.
func openCodeSession(record *Object) string {
	p, _ := record.Object("persistence")
	for _, k := range []string{"sessionId", "nativeHandle"} {
		if s, ok := p.String(k); ok && s != "" {
			return s
		}
	}
	return ""
}

// openCodeLimitFailure is the identity of the agent's last turn when it
// failed on a limit, else "".
func (e *Engine) openCodeLimitFailure(ctx context.Context, record *Object, id Identity) (string, error) {
	session := openCodeSession(record)
	if session == "" {
		return "", nil
	}
	t, ok, err := e.openCodeDB(id).LastTurn(ctx, session)
	if err != nil || !ok || t.Outcome != "quota" {
		return "", err
	}
	return mustDigest([]any{"opencode-limit", session, t.ID, t.Message}), nil
}
