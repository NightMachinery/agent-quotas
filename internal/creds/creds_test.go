package creds

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// fakeSecurity is /usr/bin/security over a map: it records every command.
type fakeSecurity struct {
	items map[string]string
	calls []procx.Cmd
}

func (f *fakeSecurity) Run(_ context.Context, c procx.Cmd) (procx.Result, error) {
	f.calls = append(f.calls, c)
	notFound := procx.Result{ExitCode: 44, Stderr: []byte("security: The specified item could not be found in the keychain.")}
	switch c.Argv[1] {
	case "find-generic-password":
		v, ok := f.items[c.Argv[3]]
		if !ok {
			return notFound, errors.New("exit status 44")
		}
		return procx.Result{Stdout: []byte(v + "\n")}, nil
	case "delete-generic-password":
		if _, ok := f.items[c.Argv[3]]; !ok {
			return notFound, errors.New("exit status 44")
		}
		delete(f.items, c.Argv[3])
		return procx.Result{}, nil
	case "-i":
		parts := strings.Fields(string(c.Stdin))
		// add-generic-password -U -s SERVICE -a ACCOUNT -w SECRET
		if len(parts) != 8 || parts[0] != "add-generic-password" {
			return procx.Result{ExitCode: 1}, errors.New("bad command")
		}
		f.items[parts[3]] = parts[7]
		return procx.Result{}, nil
	}
	return procx.Result{ExitCode: 1}, errors.New("unexpected")
}

func TestKeychainSecretOnlyOnStdin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Keychain is macOS only")
	}
	fs := &fakeSecurity{items: map[string]string{}}
	k := Keychain{Runner: fs, Account: "tester"}
	ctx := context.Background()
	if v, err := k.Get(ctx, "svc.one"); v != "" || err != nil {
		t.Fatalf("missing item: %q %v", v, err)
	}
	const secret = "sk-or-v1-fakesecret9876"
	if err := k.Set(ctx, "svc.one", secret); err != nil {
		t.Fatal(err)
	}
	for _, c := range fs.calls {
		if strings.Contains(strings.Join(c.Argv, " "), secret) {
			t.Errorf("secret in argv: %v", c.Argv)
		}
	}
	if v, _ := k.Get(ctx, "svc.one"); v != secret {
		t.Errorf("read back %q", v)
	}
	if err := k.Delete(ctx, "svc.one"); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(ctx, "svc.one"); err != nil {
		t.Errorf("deleting a missing item: %v", err)
	}
	// Anything that could split the security -i line is refused.
	for _, bad := range []string{"has space1", "quote\"d12345", "line\nbreak12", "short"} {
		if err := k.Set(ctx, "svc.one", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := k.Set(ctx, "bad service", secret); err == nil {
		t.Error("accepted a bad service name")
	}
}

type mapStore map[string]string

func (m mapStore) Get(_ context.Context, s string) (string, error) { return m[s], nil }
func (m mapStore) Set(_ context.Context, s, v string) error        { m[s] = v; return nil }
func (m mapStore) Delete(_ context.Context, s string) error        { delete(m, s); return nil }

func TestLookup(t *testing.T) {
	ctx := context.Background()
	store := mapStore{"svc": "from-keychain"}
	t.Setenv("AQ_TEST_KEY", "")
	if v, src, _ := Lookup(ctx, store, "AQ_TEST_KEY", "svc"); v != "from-keychain" || src != "keychain" {
		t.Errorf("keychain: %q %q", v, src)
	}
	t.Setenv("AQ_TEST_KEY", "from-env")
	if v, src, _ := Lookup(ctx, store, "AQ_TEST_KEY", "svc"); v != "from-env" || src != "env" {
		t.Errorf("env first: %q %q", v, src)
	}
	t.Setenv("AQ_TEST_KEY", "")
	if v, _, _ := Lookup(ctx, store, "AQ_TEST_KEY", "-"); v != "" {
		t.Errorf("\"-\" reads no store: %q", v)
	}
	if Last4("abcdefgh") != "…efgh" || Last4("abc") != "•••" {
		t.Errorf("last4 %q %q", Last4("abcdefgh"), Last4("abc"))
	}
}
