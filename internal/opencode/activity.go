package opencode

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// ORActivity is one row of GET /activity: one UTC day's use of one model
// endpoint across the whole OpenRouter account. It needs a management key.
type ORActivity struct {
	Date        string  `json:"date"`
	Model       string  `json:"model"`
	Permaslug   string  `json:"model_permaslug"`
	EndpointID  string  `json:"endpoint_id"`
	Provider    string  `json:"provider_name"`
	Usage       float64 `json:"usage"`
	BYOK        float64 `json:"byok_usage_inference"`
	Requests    int     `json:"requests"`
	Prompt      int64   `json:"prompt_tokens"`
	Completion  int64   `json:"completion_tokens"`
	Reasoning   int64   `json:"reasoning_tokens"`
	CachedInput int64   `json:"cached_tokens"`
}

// ActivityDays is how many completed UTC days GET /activity covers.
const ActivityDays = 30

// Activity reads the account's daily use over the last completed UTC days.
func (o OpenRouter) Activity(ctx context.Context, managementKey string) ([]ORActivity, error) {
	var out []ORActivity
	if err := o.get(ctx, managementKey, "/activity", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ManagementKeyEnv names the environment variable read before the Keychain.
const ManagementKeyEnv = "OPENROUTER_MANAGEMENT_KEY"

// ManagementKey finds an OpenRouter management key: $OPENROUTER_MANAGEMENT_KEY,
// else the macOS Keychain generic password named by
// opencode.openrouter_management_keychain. "" with a nil error means none is
// stored. The key is read at call time and never logged.
func ManagementKey(ctx context.Context, cfg *config.Config, runner procx.Runner) (string, error) {
	if s := strings.TrimSpace(os.Getenv(ManagementKeyEnv)); s != "" {
		return s, nil
	}
	service := cfg.OpenCode.OpenRouterManagementKeychain
	if runtime.GOOS != "darwin" || service == "" || service == "-" {
		return "", nil
	}
	res, err := runner.Run(ctx, procx.Cmd{Argv: []string{"/usr/bin/security", "find-generic-password", "-s", service, "-w"},
		Timeout: 10 * time.Second})
	if res.ExitCode == 44 { // errSecItemNotFound
		return "", nil
	}
	if err != nil {
		// stderr names the item, never its secret.
		return "", fmt.Errorf("keychain %q: %s", service, strings.TrimSpace(string(res.Stderr)))
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

// ActivityRows turns activity into spend rows of the given OpenCode
// provider, one per UTC day and model, dropping days before since.
func ActivityRows(acts []ORActivity, provider, since string) []SpendRow {
	type key struct{ date, model string }
	sums := map[key]*SpendRow{}
	var order []key
	for _, a := range acts {
		if a.Date < since {
			continue
		}
		date := a.Date
		if len(date) > 10 {
			date = date[:10]
		}
		k := key{date, a.Model}
		r, ok := sums[k]
		if !ok {
			r = &SpendRow{Date: date, Provider: provider, Model: a.Model}
			sums[k] = r
			order = append(order, k)
		}
		r.Calls += a.Requests
		r.Cost += a.Usage
		r.Input += max(0, a.Prompt-a.CachedInput)
		r.CacheRead += a.CachedInput
		// completion_tokens includes the reasoning tokens.
		r.Output += max(0, a.Completion-a.Reasoning)
		r.Reasoning += a.Reasoning
	}
	out := make([]SpendRow, 0, len(order))
	for _, k := range order {
		out = append(out, *sums[k])
	}
	return out
}
