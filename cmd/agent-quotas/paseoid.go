package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ownPaseoID is the Paseo agent this command runs inside, or "":
// PASEO_AGENT_ID, else what "agent-desk whoami --paseo-id" says. An
// OpenCode agent's shell has no PASEO_AGENT_ID (Paseo runs one OpenCode
// server for all of them); agent-desk finds its agent through Paseo's
// records, and is the one place that lookup lives. Without agent-desk on
// PATH, only the variable counts.
func ownPaseoID() string {
	if id := os.Getenv("PASEO_AGENT_ID"); id != "" {
		return id
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "agent-desk", "whoami", "--paseo-id").Output()
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(out))
	if !uuidRE.MatchString(id) {
		return ""
	}
	return id
}
