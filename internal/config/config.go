// Package config loads agent-quotas' configuration and resolves its paths.
// Every key is optional; see docs/design.md, "Configuration".
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ClaudeProfile is one Claude Code seat.
type ClaudeProfile struct {
	Name string `json:"name"`
	// ConfigDir is CLAUDE_CONFIG_DIR for this seat; empty means the default
	// seat (no variable set, ~/.claude.json, unsuffixed Keychain service).
	ConfigDir string `json:"config_dir"`
	// TokenEnv names an environment variable holding a long-lived token.
	TokenEnv string `json:"token_env,omitempty"`
}

// Claude configures the Claude reader.
type Claude struct {
	Profiles         []ClaudeProfile `json:"profiles"`
	UserAgent        string          `json:"user_agent,omitempty"`
	TokenDir         string          `json:"token_dir,omitempty"`
	MinIntervalS     int             `json:"min_interval_s,omitempty"`
	TimeoutS         int             `json:"timeout_s,omitempty"`
	KeychainTimeoutS int             `json:"keychain_timeout_s,omitempty"`
	// LimitResets lists and uses the accounts' one-time limit resets through
	// undocumented calls that Anthropic answers only to Claude Code: with it
	// on, the reader names itself Claude Code.
	LimitResets bool `json:"limit_resets,omitempty"`
}

// CodexHome is one CODEX_HOME whose auth snapshots are accounts.
type CodexHome struct {
	Name      string `json:"name"`
	CodexHome string `json:"codex_home"`
}

// Codex configures the Codex reader.
type Codex struct {
	Homes         []CodexHome `json:"homes"`
	AuthBackupDir string      `json:"auth_backup_dir,omitempty"`
	FullPct       float64     `json:"full_pct,omitempty"`
	MinIntervalS  int         `json:"min_interval_s,omitempty"`
	TimeoutS      int         `json:"timeout_s,omitempty"`
	Binary        string      `json:"codex_binary,omitempty"`
	// Prime is which unstarted usage windows the daemon starts with one tiny
	// request (codex/prime.go): "all" (5h and weekly, the default), "weekly"
	// or "off".
	Prime string `json:"prime,omitempty"`
	// PrimeModel is the model of that request (default gpt-6-luna).
	PrimeModel string `json:"prime_model,omitempty"`
}

// AgyAccount is one Antigravity account.
type AgyAccount struct {
	Name      string `json:"name"`
	Label     string `json:"label,omitempty"`
	GeminiDir string `json:"gemini_dir"`
	// CacheFile overrides the statusline cache location.
	CacheFile string `json:"cache_file,omitempty"`
}

// Agy configures the Antigravity reader.
type Agy struct {
	Accounts          []AgyAccount `json:"accounts"`
	StatuslineMaxAgeS *int         `json:"statusline_max_age_s,omitempty"`
	MinIntervalS      int          `json:"min_interval_s,omitempty"`
	// SlowFallbackS is the least time between two unforced slow-path runs
	// (a full agy start-up) for an account whose cache has nothing.
	SlowFallbackS int `json:"slow_fallback_s,omitempty"`
	// ActiveRefreshS is the least time between two slow-path runs for an
	// account used since its cache was written (agy without a statusline,
	// such as Paseo's `agy acp`). 0 means the default, 300; -1 turns it off.
	ActiveRefreshS int `json:"active_refresh_s,omitempty"`
	// StaleRefreshS is how old the daemon lets an account's reading grow
	// before it re-reads it with the slow path, used or not; it also
	// re-reads once a pool's reset has passed since the reading. 0 means
	// the default, 3600; -1 turns it off.
	StaleRefreshS int    `json:"stale_refresh_s,omitempty"`
	TimeoutS      int    `json:"timeout_s,omitempty"`
	Binary        string `json:"agy_binary,omitempty"`
}

// OpenCodeProvider configures one OpenCode provider as a seat. Discovered
// providers need no entry; an entry overrides a discovered one with the same
// id, or adds a provider discovery cannot see.
type OpenCodeProvider struct {
	// ID is the OpenCode provider id, the prefix of its models
	// ("openrouter" in "openrouter/z-ai/glm-5.4"). The account is
	// opencode:<id>.
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Kind is how the seat is read: "openrouter" (the OpenRouter key and
	// credits API) or "turns" (only the outcomes of OpenCode's own turns).
	// Empty means openrouter for a provider whose id or base URL is
	// OpenRouter's, else turns.
	Kind string `json:"kind,omitempty"`
	// MonthlyReset is any past instant (RFC 3339) at which the plan's quota
	// resets, repeated monthly: the subscription's start for a plan that
	// resets on its anniversary. A seat blocked by a quota failure is
	// presumed usable again at the next such instant after the failure.
	MonthlyReset string `json:"monthly_reset,omitempty"`
	// Probe sends a minimal request (one word, one output token) while a
	// "turns" seat is blocked, to see whether its quota is back; nil means
	// true. False never probes: the seat waits for its reset or a later
	// successful turn.
	Probe *bool `json:"probe,omitempty"`
	// ProbeModel is the model the probe asks; "" picks the lightest-named
	// of the provider's configured models (flash, lite, mini, ...).
	ProbeModel string `json:"probe_model,omitempty"`
	// Disabled drops a discovered provider.
	Disabled bool `json:"disabled,omitempty"`
}

// OpenCode configures the OpenCode reader: one seat per OpenCode provider.
type OpenCode struct {
	// Discover lists the providers in OpenCode's config and auth.json;
	// nil means true.
	Discover *bool `json:"discover,omitempty"`
	// ConfigDir holds opencode.json(c); "" means
	// ${XDG_CONFIG_HOME:-~/.config}/opencode.
	ConfigDir string `json:"config_dir,omitempty"`
	// DataDir holds auth.json and opencode.db; "" means
	// ${XDG_DATA_HOME:-~/.local/share}/opencode.
	DataDir   string             `json:"data_dir,omitempty"`
	Providers []OpenCodeProvider `json:"providers,omitempty"`
	// OpenRouterManagementKeychain is the macOS Keychain service (a generic
	// password) holding an OpenRouter management key; with one, the spend
	// history covers the whole OpenRouter account (GET /api/v1/activity).
	// $OPENROUTER_MANAGEMENT_KEY is read first. "" means
	// "agent-quotas.openrouter-management"; "-" reads no Keychain.
	OpenRouterManagementKeychain string `json:"openrouter_management_keychain,omitempty"`
	// BlBinary is Alibaba's Model Studio CLI (npm bailian-cli). When it is
	// installed and signed in (bl auth login --oauth --console-site
	// international), an Alibaba Token Plan seat reads its quota with
	// "bl usage token-plan --output json". "-" never runs it.
	BlBinary string `json:"bl_binary,omitempty"`
	// AlibabaAccessKeyIDKeychain and AlibabaAccessKeySecretKeychain are the
	// Keychain services holding a RAM user's AccessKey; with one, an Alibaba
	// Token Plan seat reads its exact Credits from Model Studio's
	// GetSubscriptionSeatDetails. $ALIBABA_CLOUD_ACCESS_KEY_ID and
	// $ALIBABA_CLOUD_ACCESS_KEY_SECRET are read first. "" means
	// "agent-quotas.alibaba-access-key-id" and
	// "agent-quotas.alibaba-access-key-secret"; "-" reads no Keychain.
	AlibabaAccessKeyIDKeychain     string `json:"alibaba_access_key_id_keychain,omitempty"`
	AlibabaAccessKeySecretKeychain string `json:"alibaba_access_key_secret_keychain,omitempty"`
	// AlibabaEndpoint is Model Studio's OpenAPI endpoint; "" means the
	// international one, https://modelstudio.ap-southeast-1.aliyuncs.com.
	AlibabaEndpoint string `json:"alibaba_endpoint,omitempty"`
	// AlibabaSeatID picks the seat to show when the account has several;
	// "" shows the first active seat with a Credits cycle.
	AlibabaSeatID string `json:"alibaba_seat_id,omitempty"`
	// MinIntervalS is the least time between two reads of one seat.
	MinIntervalS int `json:"min_interval_s,omitempty"`
	// LookbackDays bounds how far back OpenCode's turns are read.
	LookbackDays int    `json:"lookback_days,omitempty"`
	TimeoutS     int    `json:"timeout_s,omitempty"`
	Sqlite3      string `json:"sqlite3_binary,omitempty"`
}

// OpenAI configures the OpenAI API credit reader (openai:api). The account
// exists while an admin key is stored.
type OpenAI struct {
	// AdminKeychain is the macOS Keychain service (a generic password)
	// holding an OpenAI admin key. $OPENAI_ADMIN_KEY is read first. "" means
	// "agent-quotas.openai-admin"; "-" reads no Keychain.
	AdminKeychain string `json:"admin_keychain,omitempty"`
	// BaseURL is the API's base; "" means https://api.openai.com/v1.
	BaseURL string `json:"base_url,omitempty"`
	// MinIntervalS is the least time between two reads.
	MinIntervalS int `json:"min_interval_s,omitempty"`
	TimeoutS     int `json:"timeout_s,omitempty"`
}

// DiscoverEnabled reports whether OpenCode's own files are searched.
func (o OpenCode) DiscoverEnabled() bool { return o.Discover == nil || *o.Discover }

// Poll configures scheduling shared by all pollers.
type Poll struct {
	ForceFloorS int `json:"force_floor_s,omitempty"`
	BackoffMaxS int `json:"backoff_max_s,omitempty"`
	// BlockedGraceS is how long after a blocking window's reset the account
	// is polled again.
	BlockedGraceS int `json:"blocked_grace_s,omitempty"`
	// SavedResetS is how often a blocked account that holds an unused reset
	// is polled: its owner may spend the reset at any moment, and nothing
	// announces it.
	SavedResetS int `json:"saved_reset_s,omitempty"`
}

// Paseo configures the Paseo auto-continue engine.
type Paseo struct {
	// Enabled runs the Paseo engine in the daemon; nil means true. It is
	// safe beside the old Python workers: both take the registration's lock
	// and record the claim before sending.
	Enabled          *bool    `json:"enabled,omitempty"`
	Homes            []string `json:"homes"`
	RegistrationsDir string   `json:"registrations_dir,omitempty"`
	SendBehavior     string   `json:"send_behavior,omitempty"`
	Binary           string   `json:"paseo_binary,omitempty"`
	// DeskCommand is agent-desk's command, where it is installed; a paused
	// agent's resume prompt is what `<DeskCommand> prompt resume <id> --why
	// <why> --since <time>` and more prints; "" sends `Continue` and why.
	DeskCommand string `json:"desk_command,omitempty"`
	// DefaultAutoContinue enables auto-continue once for recently active main
	// agents without a prior decision.
	DefaultAutoContinue bool `json:"default_auto_continue,omitempty"`
	// TransientResumes also resumes registered agents whose turn failed on a
	// temporary provider error (a timeout, an overload, a 5xx, a dropped
	// stream), with backoff and a cap; nil means true.
	TransientResumes *bool `json:"transient_resumes,omitempty"`
}

// AutoContinueEnabled reports whether the daemon runs the Paseo engine.
func (p Paseo) AutoContinueEnabled() bool { return p.Enabled == nil || *p.Enabled }

// TransientResumesEnabled reports whether transient failures are resumed.
func (p Paseo) TransientResumesEnabled() bool {
	return p.TransientResumes == nil || *p.TransientResumes
}

// Native configures the native auto-continue engine.
type Native struct {
	// Enabled runs the native engine in the daemon; nil means false, since
	// the old armed tmux jobs would type Continue. a second time. Turning it
	// on is the cutover switch.
	Enabled          *bool          `json:"enabled,omitempty"`
	RegistrationsDir string         `json:"registrations_dir,omitempty"`
	LiveListCommand  []string       `json:"live_list_command,omitempty"`
	Text             string         `json:"text,omitempty"`
	GraceS           int            `json:"grace_s,omitempty"`
	ActivitySlackS   int            `json:"activity_slack_s,omitempty"`
	IdleMinS         map[string]int `json:"idle_min_s,omitempty"`
	LogFile          string         `json:"log_file,omitempty"`
}

// Keeper configures the cache policy for idle Paseo agents (docs/design.md,
// "Keeper").
type Keeper struct {
	// Enabled runs the keeper's observations and sends; nil means false.
	// The read API answers either way.
	Enabled *bool `json:"enabled,omitempty"`
	// DefaultPolicy is applied once to recently active main agents (not
	// subagents) without a decided policy: off (default), compact or warm.
	DefaultPolicy string `json:"default_policy,omitempty"`
	// TTLSeconds is the prompt-cache lifetime per provider (claude, codex, agy).
	TTLSeconds               map[string]int `json:"ttl_seconds,omitempty"`
	LeadSeconds              int            `json:"lead_seconds,omitempty"`
	QuietSeconds             int            `json:"quiet_seconds,omitempty"`
	WarmHours                float64        `json:"warm_hours,omitempty"`
	PingText                 string         `json:"ping_text,omitempty"`
	SendBehavior             string         `json:"send_behavior,omitempty"`
	CompactionTimeoutSeconds int            `json:"compaction_timeout_seconds,omitempty"`
	// CompactionFile holds min_context_tokens; "" means ~/.compaction.yaml.
	CompactionFile string `json:"compaction_file,omitempty"`
}

// DefaultPingText is the keepalive ping; it starts with the keeper marker.
const DefaultPingText = "[agent-quotas keepalive] Automatic cache keepalive from agent-quotas, not the user: reply with one word and make no tool calls."

// Notify configures notifications.
type Notify struct {
	// Command is an argv; the title and the body are appended. Empty means
	// osascript's display notification.
	Command []string `json:"command,omitempty"`
}

// Config is the whole file.
type Config struct {
	Claude Claude `json:"claude"`
	Codex  Codex  `json:"codex"`
	Agy    Agy    `json:"agy"`
	// OpenCode seats: OpenRouter, Alibaba's Token Plan and any other
	// provider OpenCode is configured with.
	OpenCode OpenCode `json:"opencode"`
	OpenAI   OpenAI   `json:"openai"`
	Poll     Poll     `json:"poll"`
	Paseo    Paseo    `json:"paseo"`
	Native   Native   `json:"native"`
	Keeper   Keeper   `json:"keeper"`
	Notify   Notify   `json:"notify"`
	// Env is extra environment for the commands the daemon runs (PATH, ...).
	Env map[string]string `json:"env,omitempty"`
}

// Home returns the user's home directory.
func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// Expand expands a leading ~ to the home directory.
func Expand(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// StateHome is ${XDG_STATE_HOME:-~/.local/state}.
func StateHome() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return v
	}
	return filepath.Join(Home(), ".local", "state")
}

// ConfigHome is ${XDG_CONFIG_HOME:-~/.config}.
func ConfigHome() string {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return v
	}
	return filepath.Join(Home(), ".config")
}

// StateDir is the daemon's private state directory.
func StateDir() string {
	if v := os.Getenv("AGENT_QUOTAS_STATE_DIR"); v != "" {
		return v
	}
	return filepath.Join(StateHome(), "agent-quotas")
}

// SocketPath is the daemon's unix socket.
func SocketPath() string {
	if v := os.Getenv("AGENT_QUOTAS_SOCKET"); v != "" {
		return v
	}
	return filepath.Join(StateDir(), "agent-quotas.sock")
}

// Path is the configuration file.
func Path() string {
	if v := os.Getenv("AGENT_QUOTAS_CONFIG"); v != "" {
		return v
	}
	return filepath.Join(ConfigHome(), "agent-quotas", "config.json")
}

// AgentSessionsDir is the shared session registry root of the shell tools.
func AgentSessionsDir() string {
	return filepath.Join(StateHome(), "agent-sessions")
}

// Load reads the file at path, or returns the defaults when it is absent.
func Load(path string) (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	c.applyDefaults()
	return c, c.validate()
}

func (c *Config) applyDefaults() {
	if len(c.Claude.Profiles) == 0 {
		c.Claude.Profiles = []ClaudeProfile{{Name: "default"}}
	}
	if c.Claude.UserAgent == "" {
		c.Claude.UserAgent = "claude-code/2.1.220"
	}
	if c.Claude.TokenDir == "" {
		c.Claude.TokenDir = "~/.keys"
	}
	if c.Claude.MinIntervalS == 0 {
		c.Claude.MinIntervalS = 300
	}
	if c.Claude.TimeoutS == 0 {
		c.Claude.TimeoutS = 15
	}
	if c.Claude.KeychainTimeoutS == 0 {
		c.Claude.KeychainTimeoutS = 30
	}
	if len(c.Codex.Homes) == 0 {
		c.Codex.Homes = []CodexHome{{Name: "default", CodexHome: "~/.codex"}}
	}
	if c.Codex.AuthBackupDir == "" {
		c.Codex.AuthBackupDir = "~/tmp/.codex-auths"
	}
	if c.Codex.FullPct == 0 {
		c.Codex.FullPct = 100
	}
	if c.Codex.MinIntervalS == 0 {
		c.Codex.MinIntervalS = 300
	}
	if c.Codex.TimeoutS == 0 {
		c.Codex.TimeoutS = 30
	}
	if c.Codex.Binary == "" {
		c.Codex.Binary = "codex"
	}
	if c.Codex.Prime == "" {
		c.Codex.Prime = "all"
	}
	if c.Codex.PrimeModel == "" {
		c.Codex.PrimeModel = "gpt-6-luna"
	}
	if len(c.Agy.Accounts) == 0 {
		c.Agy.Accounts = []AgyAccount{{Name: "m", GeminiDir: "~/.gemini"}}
	}
	if c.Agy.StatuslineMaxAgeS == nil {
		v := -1
		c.Agy.StatuslineMaxAgeS = &v
	}
	if c.Agy.MinIntervalS == 0 {
		c.Agy.MinIntervalS = 60
	}
	if c.Agy.SlowFallbackS == 0 {
		c.Agy.SlowFallbackS = 3600
	}
	if c.Agy.ActiveRefreshS == 0 {
		c.Agy.ActiveRefreshS = 300
	}
	if c.Agy.StaleRefreshS == 0 {
		c.Agy.StaleRefreshS = 3600
	}
	if c.Agy.TimeoutS == 0 {
		c.Agy.TimeoutS = 90
	}
	if c.Agy.Binary == "" {
		c.Agy.Binary = "agy"
	}
	if c.OpenCode.MinIntervalS == 0 {
		c.OpenCode.MinIntervalS = 300
	}
	if c.OpenCode.OpenRouterManagementKeychain == "" {
		c.OpenCode.OpenRouterManagementKeychain = "agent-quotas.openrouter-management"
	}
	if c.OpenCode.AlibabaAccessKeyIDKeychain == "" {
		c.OpenCode.AlibabaAccessKeyIDKeychain = "agent-quotas.alibaba-access-key-id"
	}
	if c.OpenCode.AlibabaAccessKeySecretKeychain == "" {
		c.OpenCode.AlibabaAccessKeySecretKeychain = "agent-quotas.alibaba-access-key-secret"
	}
	if c.OpenCode.BlBinary == "" {
		c.OpenCode.BlBinary = "bl"
	}
	if c.OpenCode.LookbackDays == 0 {
		c.OpenCode.LookbackDays = 40
	}
	if c.OpenCode.TimeoutS == 0 {
		c.OpenCode.TimeoutS = 20
	}
	if c.OpenCode.Sqlite3 == "" {
		c.OpenCode.Sqlite3 = "sqlite3"
	}
	if c.OpenAI.AdminKeychain == "" {
		c.OpenAI.AdminKeychain = "agent-quotas.openai-admin"
	}
	if c.OpenAI.MinIntervalS == 0 {
		c.OpenAI.MinIntervalS = 600
	}
	if c.OpenAI.TimeoutS == 0 {
		c.OpenAI.TimeoutS = 20
	}
	if c.Poll.ForceFloorS == 0 {
		c.Poll.ForceFloorS = 5
	}
	if c.Poll.BackoffMaxS == 0 {
		c.Poll.BackoffMaxS = 1800
	}
	if c.Poll.BlockedGraceS == 0 {
		c.Poll.BlockedGraceS = 90
	}
	if c.Poll.SavedResetS == 0 {
		c.Poll.SavedResetS = 60
	}
	if len(c.Paseo.Homes) == 0 {
		c.Paseo.Homes = []string{"~/.paseo"}
	}
	if c.Paseo.RegistrationsDir == "" {
		c.Paseo.RegistrationsDir = filepath.Join(AgentSessionsDir(), "auto-continue-paseo")
	}
	if c.Paseo.Binary == "" {
		c.Paseo.Binary = "paseo"
	}
	if c.Native.RegistrationsDir == "" {
		c.Native.RegistrationsDir = filepath.Join(AgentSessionsDir(), "auto-continue")
	}
	if len(c.Native.LiveListCommand) == 0 {
		c.Native.LiveListCommand = []string{"agent_session", "live-all"}
	}
	if c.Native.GraceS == 0 {
		c.Native.GraceS = 120
	}
	if c.Native.ActivitySlackS == 0 {
		c.Native.ActivitySlackS = 120
	}
	k := &c.Keeper
	if k.DefaultPolicy == "" {
		k.DefaultPolicy = "off"
	}
	// agy: Gemini's cache is best effort; about half of the calls after a
	// pause of 5 to 60 minutes still hit it, almost none after an hour.
	ttl := map[string]int{"claude": 3600, "codex": 1800, "agy": 3600}
	for p, v := range k.TTLSeconds {
		ttl[p] = v
	}
	k.TTLSeconds = ttl
	if k.LeadSeconds == 0 {
		k.LeadSeconds = 300
	}
	if k.QuietSeconds == 0 {
		k.QuietSeconds = 60
	}
	if k.WarmHours == 0 {
		k.WarmHours = 6
	}
	if k.PingText == "" {
		k.PingText = DefaultPingText
	}
	if k.SendBehavior == "" {
		k.SendBehavior = "steer"
	}
	if k.CompactionTimeoutSeconds == 0 {
		k.CompactionTimeoutSeconds = 1200
	}
	if k.CompactionFile == "" {
		k.CompactionFile = "~/.compaction.yaml"
	}
}

// KeeperEnabled reports whether the keeper may observe and send.
func (c *Config) KeeperEnabled() bool { return c.Keeper.Enabled != nil && *c.Keeper.Enabled }

func (c *Config) validate() error {
	switch c.Keeper.DefaultPolicy {
	case "off", "compact", "warm":
	default:
		return fmt.Errorf("keeper.default_policy: %q is not off, compact or warm", c.Keeper.DefaultPolicy)
	}
	if c.Keeper.WarmHours < 0 || c.Keeper.LeadSeconds < 0 || c.Keeper.QuietSeconds < 0 {
		return fmt.Errorf("keeper: negative durations are invalid")
	}
	for p, v := range c.Keeper.TTLSeconds {
		if v <= 0 {
			return fmt.Errorf("keeper.ttl_seconds.%s must be positive", p)
		}
	}
	seen := map[string]bool{}
	check := func(provider, name string) error {
		if name == "" || strings.ContainsAny(name, ": \t\n") {
			return fmt.Errorf("%s: invalid account name %q", provider, name)
		}
		id := provider + ":" + name
		if seen[id] {
			return fmt.Errorf("duplicate account %s", id)
		}
		seen[id] = true
		return nil
	}
	for _, p := range c.Claude.Profiles {
		if err := check("claude", p.Name); err != nil {
			return err
		}
	}
	for _, h := range c.Codex.Homes {
		if err := check("codex-home", h.Name); err != nil {
			return err
		}
	}
	switch c.Codex.Prime {
	case "", "all", "weekly", "off":
	default:
		return fmt.Errorf("codex.prime is %q: want all, weekly or off", c.Codex.Prime)
	}
	for _, a := range c.Agy.Accounts {
		if err := check("agy", a.Name); err != nil {
			return err
		}
	}
	for _, p := range c.OpenCode.Providers {
		if err := check("opencode", p.ID); err != nil {
			return err
		}
		switch p.Kind {
		case "", "openrouter", "turns":
		default:
			return fmt.Errorf("opencode.providers %s: kind %q is not openrouter or turns", p.ID, p.Kind)
		}
		if p.MonthlyReset != "" {
			if _, err := time.Parse(time.RFC3339, p.MonthlyReset); err != nil {
				return fmt.Errorf("opencode.providers %s: monthly_reset: %v", p.ID, err)
			}
		}
	}
	return nil
}
