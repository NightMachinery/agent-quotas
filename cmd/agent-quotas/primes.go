package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/codex"
	"github.com/NightMachinery/agent-quotas/internal/config"
)

// cmdCodexPrimes sums the daemon's Codex prime log: how many tiny requests
// it sent to start idle accounts' usage windows, and their tokens.
func cmdCodexPrimes(ctx context.Context, args []string) int {
	fs := newFlags("codex-primes")
	days := fs.Int("days", 14, "how many days back")
	if _, err := parseInterspersed(fs, args); err != nil {
		return exitUsage
	}
	out, err := codex.PrimeSummary(codex.PrimeLogPath(config.StateDir()), time.Now().AddDate(0, 0, -*days))
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-quotas: %v\n", err)
		return exitFail
	}
	fmt.Print(out)
	return exitOK
}
