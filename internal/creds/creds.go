// Package creds keeps the secrets agent-quotas can use (an OpenRouter
// management key, an Alibaba Cloud AccessKey) in the macOS Keychain, as
// generic passwords whose service names the config gives. A secret is read
// at use, never logged, and never passed in a command's arguments, where ps
// would show it: writes go to "security -i" on stdin.
package creds

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// ErrUnsupported means this host has no Keychain: use the environment.
var ErrUnsupported = errors.New("no macOS Keychain on this host")

// Store reads and writes secrets by service name.
type Store interface {
	// Get returns the secret, or "" when none is stored.
	Get(ctx context.Context, service string) (string, error)
	Set(ctx context.Context, service, secret string) error
	Delete(ctx context.Context, service string) error
}

// Keychain is the macOS login Keychain through /usr/bin/security.
type Keychain struct {
	Runner procx.Runner
	// Account is the item's account field; "" means $USER.
	Account string
}

const security = "/usr/bin/security"

// errSecItemNotFound is security's exit status for a missing item.
const errSecItemNotFound = 44

func (k Keychain) account() string {
	if k.Account != "" {
		return k.Account
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "agent-quotas"
}

// Supported reports whether this host has a Keychain to store secrets in.
func Supported() bool { return runtime.GOOS == "darwin" }

func supported() error {
	if !Supported() {
		return ErrUnsupported
	}
	return nil
}

// Get implements Store.
func (k Keychain) Get(ctx context.Context, service string) (string, error) {
	if err := supported(); err != nil {
		return "", err
	}
	res, err := k.Runner.Run(ctx, procx.Cmd{Argv: []string{security, "find-generic-password", "-s", service, "-w"},
		Timeout: 10 * time.Second})
	if res.ExitCode == errSecItemNotFound {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("keychain %q: %s", service, firstLine(res.Stderr, err))
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

// safeSecret is what may go into a security -i command line: the keys
// these providers issue are letters, digits and a little punctuation, and
// anything else (a space, a quote) could split the command.
var safeSecret = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{8,512}$`)

// ValidSecret reports whether a pasted secret has a key's shape.
func ValidSecret(s string) bool { return safeSecret.MatchString(s) }

var safeService = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Set implements Store: it adds or updates the item (-U), sending the
// command on stdin, then reads it back to confirm it holds the secret.
func (k Keychain) Set(ctx context.Context, service, secret string) error {
	if err := supported(); err != nil {
		return err
	}
	if !ValidSecret(secret) {
		return errors.New("that does not look like a key: letters, digits and . _ ~ + / = - only")
	}
	if !safeService.MatchString(service) || !safeService.MatchString(k.account()) {
		return fmt.Errorf("bad keychain service %q", service)
	}
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", service, k.account(), secret)
	res, err := k.Runner.Run(ctx, procx.Cmd{Argv: []string{security, "-i"}, Stdin: []byte(line), Timeout: 15 * time.Second})
	if err != nil {
		return fmt.Errorf("keychain %q: %s", service, firstLine(res.Stderr, err))
	}
	got, err := k.Get(ctx, service)
	if err != nil {
		return err
	}
	if got != secret {
		return fmt.Errorf("keychain %q: the item did not take the new value", service)
	}
	return nil
}

// Delete implements Store; a missing item is not an error.
func (k Keychain) Delete(ctx context.Context, service string) error {
	if err := supported(); err != nil {
		return err
	}
	res, err := k.Runner.Run(ctx, procx.Cmd{Argv: []string{security, "delete-generic-password", "-s", service},
		Timeout: 10 * time.Second})
	if err != nil && res.ExitCode != errSecItemNotFound {
		return fmt.Errorf("keychain %q: %s", service, firstLine(res.Stderr, err))
	}
	return nil
}

// firstLine is a command's first stderr line (it names the item, never a
// secret), or err.
func firstLine(stderr []byte, err error) string {
	s := strings.TrimSpace(string(stderr))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return err.Error()
	}
	return s
}

// Last4 is how a stored secret is shown: its last four characters.
func Last4(s string) string {
	if len(s) <= 4 {
		return strings.Repeat("•", len(s))
	}
	return "…" + s[len(s)-4:]
}

// Lookup finds a secret: the environment variable env first, then the
// store's item service ("" or "-" reads no store). source is "env" or
// "keychain"; "" with a nil error means none is set. A host without a
// Keychain is not an error here: only the environment counts there.
func Lookup(ctx context.Context, store Store, env, service string) (value, source string, err error) {
	if env != "" {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v, "env", nil
		}
	}
	if store == nil || service == "" || service == "-" {
		return "", "", nil
	}
	v, err := store.Get(ctx, service)
	if errors.Is(err, ErrUnsupported) {
		return "", "", nil
	}
	if err != nil || v == "" {
		return "", "", err
	}
	return v, "keychain", nil
}
