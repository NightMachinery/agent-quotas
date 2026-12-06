package main

import (
	"os"
	"path/filepath"
	"testing"
)

// ownPaseoID asks agent-desk when PASEO_AGENT_ID is unset (an OpenCode
// agent), and takes the variable when set.
func TestOwnPaseoID(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\n[ \"$1 $2\" = \"whoami --paseo-id\" ] && echo 0f7b1e2a-1111-4222-8333-444455556666\n"
	if err := os.WriteFile(filepath.Join(dir, "agent-desk"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("PASEO_AGENT_ID", "")
	if got := ownPaseoID(); got != "0f7b1e2a-1111-4222-8333-444455556666" {
		t.Fatalf("from agent-desk: %q", got)
	}
	t.Setenv("PASEO_AGENT_ID", "aaaaaaaa-1111-4222-8333-444455556666")
	if got := ownPaseoID(); got != "aaaaaaaa-1111-4222-8333-444455556666" {
		t.Fatalf("from the variable: %q", got)
	}
	t.Setenv("PASEO_AGENT_ID", "")
	t.Setenv("PATH", t.TempDir()) // no agent-desk
	if got := ownPaseoID(); got != "" {
		t.Fatalf("without agent-desk: %q", got)
	}
}
