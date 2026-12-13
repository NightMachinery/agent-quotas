package paseo

import "testing"

// QuotaError knows each provider's wording of a spent quota, and nothing else.
func TestQuotaErrorWording(t *testing.T) {
	for s, want := range map[string]bool{
		"You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits": true,
		"Your workspace is out of credits. Ask your workspace owner to refill in order to continue.":     true,
		"You've hit your 5-hour limit · resets 9:30pm (Europe/Berlin)":                                   true,
		"Individual quota reached. Please upgrade your subscription to increase your limits.":            true,
		"The stream was interrupted.":                              false,
		"This request requires more credits, or fewer max_tokens.": false,
		"Not logged in · Please run /login":                        false,
	} {
		if got := QuotaError.MatchString(s); got != want {
			t.Errorf("QuotaError(%q) = %v, want %v", s, got, want)
		}
	}
}
