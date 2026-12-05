package alibaba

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
)

// The AccessKey's environment variables, Alibaba Cloud's own names; they
// are read before the Keychain.
const (
	EnvAccessKeyID     = "ALIBABA_CLOUD_ACCESS_KEY_ID"
	EnvAccessKeySecret = "ALIBABA_CLOUD_ACCESS_KEY_SECRET"
)

// DefaultEndpoint is the international (Singapore) Model Studio endpoint,
// the only one the seat-detail page gives.
const DefaultEndpoint = "https://modelstudio.ap-southeast-1.aliyuncs.com"

const (
	action   = "GetSubscriptionSeatDetails"
	seatPath = "/tokenplan/subscription/seat-detail"
	// version is the only one the action answers to: 2023-09-30, which
	// Alibaba's error-code table names for seat operations, is refused with
	// InvalidVersion on both the Singapore and the Beijing endpoint
	// (checked 2026-12-05).
	version     = "2026-02-10"
	pageSize    = 50
	maxPages    = 10
	maxErrorLen = 240
)

// Equity is one entitlement of a seat; a Token Plan's is EquityType CREDITS.
type Equity struct {
	Type       string   `json:"EquityType"`
	CycleStart float64  `json:"CycleStartTime"` // Unix ms
	CycleEnd   float64  `json:"CycleEndTime"`   // Unix ms
	Total      *float64 `json:"CycleTotalValue"`
	Surplus    *float64 `json:"CycleSurplusValue"`
}

// Seat is one seat of a Token Plan subscription.
type Seat struct {
	SeatID   string   `json:"SeatId"`
	Spec     string   `json:"SpecType"` // standard, pro or max
	Status   string   `json:"Status"`   // NORMAL, LIMIT, ...
	Assigned string   `json:"AssignedStatus"`
	Equities []Equity `json:"EquityList"`
}

// Credits is the seat's current Credits cycle, if it has one.
func (s Seat) Credits() (Equity, bool) {
	for _, e := range s.Equities {
		if strings.EqualFold(e.Type, "CREDITS") && e.Total != nil && e.Surplus != nil {
			return e, true
		}
	}
	return Equity{}, false
}

// Describe summarises seats for a confirmation line, without figures.
func Describe(seats []Seat) string {
	withCredits := 0
	for _, s := range seats {
		if _, ok := s.Credits(); ok {
			withCredits++
		}
	}
	n := strconv.Itoa(len(seats)) + " seat"
	if len(seats) != 1 {
		n += "s"
	}
	return fmt.Sprintf("%s, %d with a Credits cycle", n, withCredits)
}

// NoSeatHelp says why a valid AccessKey reads no Credits: the seat API
// covers Token Plan Team Edition seats only, and a Personal Edition plan has
// no AccessKey API (its usage is in the console, and in the bl CLI once it
// is signed in to the console).
func NoSeatHelp(seats []Seat) string {
	what := "lists no Token Plan seat for this account"
	if len(seats) > 0 {
		what = "lists " + Describe(seats) + ", none with a current Credits cycle"
	}
	return "the key is valid, but Alibaba " + what + ". Exact Credits come only from " +
		"Token Plan Team Edition seats; a Personal Edition plan has no AccessKey API. " +
		"For a Personal plan, install Alibaba's bl CLI (npm i -g bailian-cli) and sign it in with " +
		"bl auth login --oauth --console-site international: agent-quotas then reads the console's usage percentage"
}

// APIError is Alibaba's refusal: its code and message, never the key.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	msg := e.Message
	if len(msg) > maxErrorLen {
		msg = msg[:maxErrorLen] + "…"
	}
	if e.Code == "" {
		return fmt.Sprintf("Alibaba answered HTTP %d: %s", e.Status, msg)
	}
	return fmt.Sprintf("Alibaba refused (%s): %s", e.Code, msg)
}

// Client calls GetSubscriptionSeatDetails with an AccessKey.
type Client struct {
	HTTP     *http.Client
	Endpoint string // "" means DefaultEndpoint
	KeyID    string
	Secret   string
	// Now and Nonce are replaced in tests.
	Now   func() time.Time
	Nonce func() string
}

// SeatDetails lists the account's Token Plan seats, every page.
func (c Client) SeatDetails(ctx context.Context) ([]Seat, error) {
	if c.KeyID == "" || c.Secret == "" {
		return nil, errors.New("no Alibaba AccessKey")
	}
	var seats []Seat
	for page := 1; page <= maxPages; page++ {
		items, total, err := c.page(ctx, version, page)
		if err != nil {
			return nil, err
		}
		seats = append(seats, items...)
		if len(items) == 0 || len(seats) >= total {
			break
		}
	}
	return seats, nil
}

type seatResponse struct {
	Success *bool  `json:"Success"`
	Code    string `json:"Code"`
	Message string `json:"Message"`
	Data    struct {
		Items []Seat `json:"Items"`
		Total int    `json:"Total"`
	} `json:"Data"`
}

func (c Client) page(ctx context.Context, ver string, page int) ([]Seat, int, error) {
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	base, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil || base.Host == "" {
		return nil, 0, fmt.Errorf("bad Alibaba endpoint %q", endpoint)
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	mkNonce := nonce
	if c.Nonce != nil {
		mkNonce = c.Nonce
	}
	q := url.Values{"PageNo": {strconv.Itoa(page)}, "PageSize": {strconv.Itoa(pageSize)}}
	sr := signedRequest{Method: http.MethodGet, Path: base.Path + seatPath, Query: q, Payload: EmptyHash,
		Headers: map[string]string{
			"host":                  base.Host,
			"x-acs-action":          action,
			"x-acs-version":         ver,
			"x-acs-date":            acsDate(now()),
			"x-acs-signature-nonce": mkNonce(),
			"x-acs-content-sha256":  EmptyHash,
		}}
	u := *base
	u.Path = sr.Path
	u.RawQuery = canonicalQuery(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range sr.Headers {
		if k != "host" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Authorization", sr.authorization(c.KeyID, c.Secret))
	req.Header.Set("Accept", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("Alibaba seat details: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out seatResponse
	jerr := json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK || (out.Success != nil && !*out.Success) {
		msg := out.Message
		if jerr != nil || (msg == "" && out.Code == "") {
			msg = strings.TrimSpace(string(body))
		}
		return nil, 0, &APIError{Status: resp.StatusCode, Code: out.Code, Message: msg}
	}
	if jerr != nil {
		return nil, 0, fmt.Errorf("Alibaba seat details: not JSON: %w", jerr)
	}
	return out.Data.Items, out.Data.Total, nil
}

// PickSeat chooses the seat to show: the one named, else the first NORMAL
// seat with a Credits cycle, else any with one.
func PickSeat(seats []Seat, id string) (Seat, Equity, bool) {
	var fallback *Seat
	for i, s := range seats {
		if _, ok := s.Credits(); !ok {
			continue
		}
		if id != "" {
			if s.SeatID == id {
				e, _ := s.Credits()
				return s, e, true
			}
			continue
		}
		if s.Status == "NORMAL" {
			e, _ := s.Credits()
			return s, e, true
		}
		if fallback == nil {
			fallback = &seats[i]
		}
	}
	if fallback != nil {
		e, _ := fallback.Credits()
		return *fallback, e, true
	}
	return Seat{}, Equity{}, false
}
