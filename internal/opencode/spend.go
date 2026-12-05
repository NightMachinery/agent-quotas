package opencode

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// SpendRow is one day's use of one model through OpenCode on this machine.
// Cost is what OpenCode recorded per call (for OpenRouter, the cost the API
// reported); a flat-rate plan records 0, so its tokens are the measure.
type SpendRow struct {
	Date       string  `json:"date"` // local day, YYYY-MM-DD
	Provider   string  `json:"provider"`
	Model      string  `json:"model"`
	Calls      int     `json:"calls"`
	Cost       float64 `json:"cost"`
	Input      int64   `json:"input_tokens"`
	Output     int64   `json:"output_tokens"`
	Reasoning  int64   `json:"reasoning_tokens"`
	CacheRead  int64   `json:"cache_read_tokens"`
	CacheWrite int64   `json:"cache_write_tokens"`
}

// Spend sums the assistant calls since the given time per local day,
// provider and model, ordered by day, provider, model.
func (d DB) Spend(ctx context.Context, since time.Time) ([]SpendRow, error) {
	sql := fmt.Sprintf(`SELECT date(time_created/1000,'unixepoch','localtime') AS d,
  json_extract(data,'$.model.providerID') AS provider,
  json_extract(data,'$.model.id') AS model,
  count(*) AS calls,
  total(json_extract(data,'$.cost')) AS cost,
  total(json_extract(data,'$.tokens.input')) AS input,
  total(json_extract(data,'$.tokens.output')) AS output,
  total(json_extract(data,'$.tokens.reasoning')) AS reasoning,
  total(json_extract(data,'$.tokens.cache.read')) AS cread,
  total(json_extract(data,'$.tokens.cache.write')) AS cwrite
FROM session_message WHERE type='assistant' AND time_created >= %d
GROUP BY 1,2,3`, since.UnixMilli())
	rows, err := d.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	out := make([]SpendRow, 0, len(rows))
	i64 := func(v any) int64 { f, _ := num(v); return int64(f) }
	for _, r := range rows {
		calls, _ := num(r["calls"])
		cost, _ := num(r["cost"])
		out = append(out, SpendRow{
			Date: str(r["d"]), Provider: str(r["provider"]), Model: str(r["model"]),
			Calls: int(calls), Cost: cost, Input: i64(r["input"]), Output: i64(r["output"]),
			Reasoning: i64(r["reasoning"]), CacheRead: i64(r["cread"]), CacheWrite: i64(r["cwrite"]),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})
	return out, nil
}
