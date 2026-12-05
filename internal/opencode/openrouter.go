package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// DefaultOpenRouterURL is OpenRouter's API base.
const DefaultOpenRouterURL = "https://openrouter.ai/api/v1"

// ORBudget is one spending layer of an OpenRouter key (KeyBudget).
type ORBudget struct {
	Scope         string  `json:"scope"`
	LimitUSD      float64 `json:"limit_usd"`
	SpendUSD      float64 `json:"spend_usd"`
	RemainingUSD  float64 `json:"remaining_usd"`
	ResetInterval *string `json:"reset_interval"`
	ResetsAt      *string `json:"resets_at"`
	IncludeBYOK   bool    `json:"include_byok"`
}

// ORKey is the part of GET /key this reader uses.
type ORKey struct {
	Limit          *float64   `json:"limit"`
	LimitRemaining *float64   `json:"limit_remaining"`
	LimitReset     *string    `json:"limit_reset"`
	Usage          float64    `json:"usage"`
	UsageDaily     float64    `json:"usage_daily"`
	UsageWeekly    float64    `json:"usage_weekly"`
	UsageMonthly   float64    `json:"usage_monthly"`
	IsFreeTier     bool       `json:"is_free_tier"`
	Budgets        []ORBudget `json:"budgets"`
	Effective      *ORBudget  `json:"effective_budget"`
	FreeDaily      *struct {
		Used      int `json:"used"`
		Limit     int `json:"limit"`
		Remaining int `json:"remaining"`
	} `json:"free_model_daily_requests"`
}

// ORCredits is GET /credits: the account's purchased and used credits.
type ORCredits struct {
	TotalCredits float64 `json:"total_credits"`
	TotalUsage   float64 `json:"total_usage"`
}

// OpenRouter calls OpenRouter's key and credits endpoints.
type OpenRouter struct {
	HTTP    *http.Client
	BaseURL string
}

func (o OpenRouter) get(ctx context.Context, key, path string, into any) error {
	base := strings.TrimRight(o.BaseURL, "/")
	if base == "" {
		base = DefaultOpenRouterURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	client := o.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return &model.UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		msg := errorMessage(body)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			var retry time.Duration
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				retry = time.Duration(s) * time.Second
			}
			return &model.UpstreamError{Status: resp.StatusCode, RetryAfter: retry, Err: errors.New(msg)}
		}
		return &HTTPError{Status: resp.StatusCode, Msg: msg}
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data) == 0 {
		return fmt.Errorf("%s: unexpected response", path)
	}
	return json.Unmarshal(env.Data, into)
}

// HTTPError is a non-retryable HTTP failure (401, 403, ...).
type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg) }

func errorMessage(body []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		return env.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Key reads GET /key.
func (o OpenRouter) Key(ctx context.Context, key string) (ORKey, error) {
	var k ORKey
	err := o.get(ctx, key, "/key", &k)
	return k, err
}

// Credits reads GET /credits. OpenRouter documents it for management keys,
// but it answers an ordinary key too; a 403 means it does not for this one.
func (o OpenRouter) Credits(ctx context.Context, key string) (*ORCredits, error) {
	var c ORCredits
	if err := o.get(ctx, key, "/credits", &c); err != nil {
		var h *HTTPError
		if errors.As(err, &h) && (h.Status == 401 || h.Status == 403) {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

// nextReset is the next UTC boundary of an OpenRouter reset interval after
// t: daily at midnight, weekly on Monday, monthly on the 1st. ok is false for
// an unknown or absent interval.
func nextReset(interval string, t time.Time) (time.Time, bool) {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	switch interval {
	case "daily":
		return day.AddDate(0, 0, 1), true
	case "weekly":
		wd := (int(day.Weekday()) + 6) % 7 // Monday is 0
		return day.AddDate(0, 0, 7-wd), true
	case "monthly":
		return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC), true
	}
	return time.Time{}, false
}
