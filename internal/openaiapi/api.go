// Package openaiapi reads what is left of an OpenAI API account's prepaid
// credit. OpenAI documents no endpoint for the balance: an admin key reads
// what each day cost (GET /v1/organization/costs), so the balance is the
// amount the owner entered less what was billed since (balance.go). The
// dashboard's own endpoint (credit_grants), undocumented, is asked first and
// used when it accepts the key.
package openaiapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
)

// DefaultURL is OpenAI's API base.
const DefaultURL = "https://api.openai.com/v1"

// Client calls OpenAI's organization endpoints with an admin key.
type Client struct {
	HTTP    *http.Client
	BaseURL string
}

// HTTPError is a refusal that a retry will not change (401, 403, 404, ...).
type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg) }

func (c Client) get(ctx context.Context, key, path string, q url.Values, into any) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultURL
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return &model.UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return &model.UpstreamError{Err: err}
	}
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
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%s: unexpected response", strings.SplitN(path, "?", 2)[0])
	}
	return nil
}

func errorMessage(body []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		return clip(env.Error.Message)
	}
	return clip(strings.TrimSpace(string(body)))
}

func clip(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

// amount is a dollar value, sent as a number or as a decimal string.
type amount float64

func (a *amount) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*a = amount(f)
	return nil
}

type costsPage struct {
	Data []struct {
		StartTime int64 `json:"start_time"`
		Results   []struct {
			Amount struct {
				Value    amount `json:"value"`
				Currency string `json:"currency"`
			} `json:"amount"`
		} `json:"results"`
	} `json:"data"`
	HasMore  bool   `json:"has_more"`
	NextPage string `json:"next_page"`
}

// maxCostPages bounds one read: 180 days a page.
const maxCostPages = 12

// Costs is what the organization was billed per UTC day, in dollars, from
// since's day to now. The key is the day, "2006-01-02".
func (c Client) Costs(ctx context.Context, key string, since time.Time) (map[string]float64, error) {
	q := url.Values{"start_time": {strconv.FormatInt(utcDay(since).Unix(), 10)}, "bucket_width": {"1d"}, "limit": {"180"}}
	days := map[string]float64{}
	for range maxCostPages {
		var p costsPage
		if err := c.get(ctx, key, "/organization/costs", q, &p); err != nil {
			return nil, err
		}
		for _, b := range p.Data {
			day := time.Unix(b.StartTime, 0).UTC().Format(dayFormat)
			for _, r := range b.Results {
				if cur := r.Amount.Currency; cur != "" && !strings.EqualFold(cur, "usd") {
					return nil, fmt.Errorf("OpenAI bills this account in %s, not dollars", strings.ToUpper(clip(cur)))
				}
				days[day] += float64(r.Amount.Value)
			}
		}
		if !p.HasMore || p.NextPage == "" {
			return days, nil
		}
		q.Set("page", p.NextPage)
	}
	return nil, errors.New("OpenAI's costs did not end: the balance was entered too long ago, enter it again")
}

// Grants is the account's credit as the dashboard's own endpoint gives it.
type Grants struct {
	Granted   float64
	Used      float64
	Available float64
}

// ErrNoGrants means the endpoint does not serve this key.
var ErrNoGrants = errors.New("OpenAI does not show the balance to this key")

// CreditGrants asks the undocumented endpoint behind OpenAI's billing page.
func (c Client) CreditGrants(ctx context.Context, key string) (Grants, error) {
	var g struct {
		Granted   *amount `json:"total_granted"`
		Used      *amount `json:"total_used"`
		Available *amount `json:"total_available"`
	}
	err := c.get(ctx, key, "/dashboard/billing/credit_grants", nil, &g)
	var h *HTTPError
	switch {
	case errors.As(err, &h):
		return Grants{}, ErrNoGrants
	case err != nil:
		return Grants{}, err
	case g.Granted == nil || g.Available == nil:
		return Grants{}, ErrNoGrants
	}
	out := Grants{Granted: float64(*g.Granted), Available: float64(*g.Available)}
	if g.Used != nil {
		out.Used = float64(*g.Used)
	}
	return out, nil
}

const dayFormat = "2006-01-02"

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
