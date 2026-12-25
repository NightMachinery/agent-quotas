package openaiapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/config"
)

// Balance is the credit the owner read off OpenAI's billing page. What is
// left later is Amount less what was billed since At; DaySpent, that UTC
// day's cost when it was entered, keeps the same day's earlier calls from
// being taken off twice.
type Balance struct {
	Amount   float64 `json:"amount"`
	At       float64 `json:"at"`
	DaySpent float64 `json:"day_spent"`
}

// BalancePath is where the entered balance is kept.
func BalancePath() string { return filepath.Join(config.StateDir(), "openai-balance.json") }

// LoadBalance reads the entered balance; nil when none was entered.
func LoadBalance(path string) (*Balance, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var b Balance
	if err := json.Unmarshal(data, &b); err != nil || b.At <= 0 {
		return nil, fmt.Errorf("%s is unreadable: enter the balance again", filepath.Base(path))
	}
	return &b, nil
}

// SaveBalance replaces the entered balance.
func SaveBalance(path string, b Balance) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".openai-balance-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// RemoveBalance forgets the entered balance; a missing one is not an error.
func RemoveBalance(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ParseAmount reads a typed dollar amount: "42.5", "$42.50", "1,250.00".
func ParseAmount(s string) (float64, error) {
	bad := errors.New("enter the balance in dollars, such as 42.50")
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "$"))
	// A comma groups thousands only; "42,50" could mean 42.50 or 4,250.
	whole, frac, _ := strings.Cut(s, ".")
	if parts := strings.Split(whole, ","); len(parts) > 1 {
		if len(parts[0]) < 1 || len(parts[0]) > 3 {
			return 0, bad
		}
		for _, p := range parts[1:] {
			if len(p) != 3 {
				return 0, bad
			}
		}
		whole = strings.Join(parts, "")
	}
	if whole == "" || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, bad
	}
	f, err := strconv.ParseFloat(whole+"."+frac+"0", 64)
	if err != nil || math.IsInf(f, 0) || f > 1e7 {
		return 0, bad
	}
	return f, nil
}

// spentSince is what was billed since the balance was entered.
func (b Balance) spentSince(days map[string]float64) float64 {
	from := utcDay(time.Unix(int64(b.At), 0)).Format(dayFormat)
	var sum float64
	for day, v := range days {
		if day >= from {
			sum += v
		}
	}
	return max(0, sum-b.DaySpent)
}
