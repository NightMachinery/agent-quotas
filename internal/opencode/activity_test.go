package opencode

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

type keychainRunner struct {
	res  procx.Result
	err  error
	argv []string
}

func (k *keychainRunner) Run(_ context.Context, c procx.Cmd) (procx.Result, error) {
	k.argv = c.Argv
	return k.res, k.err
}

func TestManagementKey(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the Keychain is macOS's")
	}
	cfg, _ := setup(t)
	cfg.OpenCode.OpenRouterManagementKeychain = "agent-quotas.test-service"
	t.Setenv(ManagementKeyEnv, "")
	k := &keychainRunner{res: procx.Result{ExitCode: 44}, err: errors.New("exit status 44")}
	if key, err := ManagementKey(context.Background(), cfg, k); key != "" || err != nil {
		t.Errorf("not stored: %q %v", key, err)
	}
	if strings.Join(k.argv, " ") != "/usr/bin/security find-generic-password -s agent-quotas.test-service -w" {
		t.Errorf("argv: %v", k.argv)
	}
	k = &keychainRunner{res: procx.Result{Stdout: []byte("mgmt-fake\n")}}
	if key, _ := ManagementKey(context.Background(), cfg, k); key != "mgmt-fake" {
		t.Errorf("stored: %q", key)
	}
	t.Setenv(ManagementKeyEnv, "mgmt-env-fake")
	if key, _ := ManagementKey(context.Background(), cfg, k); key != "mgmt-env-fake" {
		t.Errorf("env first: %q", key)
	}
}
