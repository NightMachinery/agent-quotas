// Package opencode reads the seats of OpenCode providers: one account per
// provider OpenCode is configured with (opencode:openrouter,
// opencode:alibaba-model-studio, ...). OpenRouter has a key and credits API;
// other providers (Alibaba's Token Plan among them) expose no usage to an API
// key, so their verdict comes from the outcomes of OpenCode's own turns,
// read from its database. See docs/design.md, "OpenCode".
package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
)

// Kinds of seat reading.
const (
	KindOpenRouter = "openrouter"
	KindTurns      = "turns"
)

// Provider is one OpenCode provider as a seat.
type Provider struct {
	ID      string
	Label   string
	Kind    string
	BaseURL string
	// MonthlyReset is a past instant at which the plan resets, monthly;
	// zero when not configured.
	MonthlyReset time.Time
	// Package is the provider's AI SDK package ("npm" in OpenCode 1,
	// "package" in OpenCode 2): it tells an Anthropic-style API from an
	// OpenAI-compatible one.
	Package string
	// Models are the model ids configured for the provider, sorted.
	Models []string
	// Probe and ProbeModel: see config.OpenCodeProvider.
	Probe      bool
	ProbeModel string
	// apiKey is the provider's apiKey setting as written in OpenCode's
	// config ("{env:X}", "{file:path}" or a literal); never logged.
	apiKey string
	// probeSet: the config decided Probe.
	probeSet bool
}

// ConfigDir is OpenCode's config directory.
func ConfigDir(cfg *config.Config) string {
	if cfg.OpenCode.ConfigDir != "" {
		return config.Expand(cfg.OpenCode.ConfigDir)
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(config.Home(), ".config")
	}
	return filepath.Join(base, "opencode")
}

// DataDir is OpenCode's data directory (auth.json, opencode.db).
func DataDir(cfg *config.Config) string {
	if cfg.OpenCode.DataDir != "" {
		return config.Expand(cfg.OpenCode.DataDir)
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(config.Home(), ".local", "share")
	}
	return filepath.Join(base, "opencode")
}

// DBPath is OpenCode's database under a data directory.
func DBPath(dataDir string) string { return filepath.Join(dataDir, "opencode.db") }

// knownLabels names providers whose config gives no name.
var knownLabels = map[string]string{
	"openrouter":           "OpenRouter",
	"alibaba-model-studio": "Alibaba Model Studio",
	"alibaba":              "Alibaba Model Studio",
	"opencode":             "OpenCode Zen",
	"anthropic":            "Anthropic API",
	"openai":               "OpenAI API",
	"deepseek":             "DeepSeek",
	"moonshotai":           "Moonshot AI",
	"zai":                  "Z.ai",
}

// Discover lists the seats: the providers in OpenCode's config files and
// auth.json (unless discovery is off), merged with the configured ones.
func Discover(cfg *config.Config) ([]Provider, error) {
	found := map[string]*Provider{}
	var errs []string
	if cfg.OpenCode.DiscoverEnabled() {
		for _, name := range []string{"opencode.json", "opencode.jsonc", "config.json"} {
			path := filepath.Join(ConfigDir(cfg), name)
			doc, err := readJSONC(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", path, err))
				continue
			}
			addConfigProviders(found, doc)
		}
		auth, err := readAuth(DataDir(cfg))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err.Error())
		}
		for id := range auth {
			if _, ok := found[id]; !ok {
				found[id] = &Provider{ID: id}
			}
		}
	}
	for _, c := range cfg.OpenCode.Providers {
		p, ok := found[c.ID]
		if !ok {
			p = &Provider{ID: c.ID}
			found[c.ID] = p
		}
		if c.Disabled {
			delete(found, c.ID)
			continue
		}
		if c.Label != "" {
			p.Label = c.Label
		}
		if c.Kind != "" {
			p.Kind = c.Kind
		}
		if c.Probe != nil {
			p.probeSet, p.Probe = true, *c.Probe
		}
		if c.ProbeModel != "" {
			p.ProbeModel = c.ProbeModel
		}
		if c.MonthlyReset != "" {
			if t, err := time.Parse(time.RFC3339, c.MonthlyReset); err == nil {
				p.MonthlyReset = t
			}
		}
	}
	out := make([]Provider, 0, len(found))
	for _, p := range found {
		if p.Label == "" {
			p.Label = knownLabels[p.ID]
		}
		if p.Label == "" {
			p.Label = p.ID
		}
		if p.Kind == "" {
			p.Kind = KindTurns
			if p.ID == "openrouter" || isOpenRouterURL(p.BaseURL) {
				p.Kind = KindOpenRouter
			}
		}
		if !p.probeSet {
			p.Probe = p.Kind == KindTurns
		}
		sort.Strings(p.Models)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

func isOpenRouterURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Host == "openrouter.ai" || strings.HasSuffix(u.Host, ".openrouter.ai"))
}

// addConfigProviders adds the providers of one config document. OpenCode 1
// calls the map "provider" with "options"; OpenCode 2 "providers" with
// "settings".
func addConfigProviders(found map[string]*Provider, doc map[string]any) {
	for _, key := range []string{"provider", "providers"} {
		m, _ := doc[key].(map[string]any)
		for id, v := range m {
			entry, _ := v.(map[string]any)
			p, ok := found[id]
			if !ok {
				p = &Provider{ID: id}
				found[id] = p
			}
			if s, _ := entry["name"].(string); s != "" {
				p.Label = s
			}
			for _, sk := range []string{"options", "settings"} {
				settings, _ := entry[sk].(map[string]any)
				if s, _ := settings["baseURL"].(string); s != "" {
					p.BaseURL = s
				}
				if s, _ := settings["apiKey"].(string); s != "" {
					p.apiKey = s
				}
			}
			if s, _ := entry["api"].(string); s != "" && p.BaseURL == "" {
				p.BaseURL = s
			}
			for _, pk := range []string{"npm", "package"} {
				if s, _ := entry[pk].(string); s != "" {
					p.Package = s
				}
			}
			if models, ok := entry["models"].(map[string]any); ok {
				for m := range models {
					if !slices.Contains(p.Models, m) {
						p.Models = append(p.Models, m)
					}
				}
			}
		}
	}
}

// readAuth reads auth.json: provider id → credential object.
func readAuth(dataDir string) (map[string]map[string]any, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, "auth.json"))
	if err != nil {
		return nil, err
	}
	var out map[string]map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("auth.json: %w", err)
	}
	return out, nil
}

// APIKey resolves the provider's API key at read time: auth.json, then the
// apiKey setting ({env:X}, {file:path} or literal), then
// <PROVIDER>_API_KEY in the environment. The key is never stored in a
// snapshot or logged.
func (p Provider) APIKey(cfg *config.Config) (string, error) {
	if auth, err := readAuth(DataDir(cfg)); err == nil {
		if entry, ok := auth[p.ID]; ok {
			for _, k := range []string{"key", "access"} {
				if s, _ := entry[k].(string); s != "" {
					return s, nil
				}
			}
		}
	}
	if p.apiKey != "" {
		return resolveRef(p.apiKey)
	}
	env := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(p.ID)) + "_API_KEY"
	if s := os.Getenv(env); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("no API key for %s (auth.json, config apiKey or $%s)", p.ID, env)
}

// resolveRef expands OpenCode's {env:VAR} and {file:path} substitutions.
func resolveRef(v string) (string, error) {
	switch {
	case strings.HasPrefix(v, "{env:") && strings.HasSuffix(v, "}"):
		name := v[len("{env:") : len(v)-1]
		if s := os.Getenv(name); s != "" {
			return s, nil
		}
		return "", fmt.Errorf("apiKey: $%s is not set", name)
	case strings.HasPrefix(v, "{file:") && strings.HasSuffix(v, "}"):
		data, err := os.ReadFile(config.Expand(v[len("{file:") : len(v)-1]))
		if err != nil {
			return "", fmt.Errorf("apiKey file: %w", err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return v, nil
}

// readJSONC reads JSON with // and /* */ comments and trailing commas.
func readJSONC(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(stripJSONC(data), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// stripJSONC removes comments and trailing commas outside strings.
func stripJSONC(in []byte) []byte {
	out := make([]byte, 0, len(in))
	inString, escaped := false, false
	for i := 0; i < len(in); i++ {
		c := in[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
			out = append(out, c)
		case c == '/' && i+1 < len(in) && in[i+1] == '/':
			for i < len(in) && in[i] != '\n' {
				i++
			}
			if i < len(in) {
				out = append(out, '\n')
			}
		case c == '/' && i+1 < len(in) && in[i+1] == '*':
			i += 2
			for i+1 < len(in) && !(in[i] == '*' && in[i+1] == '/') {
				i++
			}
			i++
		case c == ']' || c == '}':
			// Drop a trailing comma before the closing bracket.
			j := len(out) - 1
			for j >= 0 && (out[j] == ' ' || out[j] == '\t' || out[j] == '\n' || out[j] == '\r') {
				j--
			}
			if j >= 0 && out[j] == ',' {
				out = append(out[:j], out[j+1:]...)
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}
