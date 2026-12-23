package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// TestErrorsQuoteTheStartOfTheTextOpWrites verifies error scrubbing, truncation at 200 characters, and locked-vault detection.
func TestErrorsQuoteTheStartOfTheTextOpWrites(t *testing.T) {
	long := strings.Repeat("e", 199) + "xy"
	for text, want := range map[string]string{
		"":                                      "1Password did not unlock: op did not return a session token.",
		"\x1b[31m[ERROR]\x1b[0m bad password\n": "1Password did not unlock: [ERROR] bad password.",
		" \x1c" + long:                          "1Password did not unlock: " + strings.Repeat("e", 199) + "x.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("unlockError(%q) = %v, want %q", text, err, want)
		}
	}
	if err := runError("\x1b[1m"+long+"\x1b[0m", false); err == nil || err.Error() != "op failed: "+strings.Repeat("e", 199)+"x." {
		t.Errorf("runError(long) = %v, want truncated error", err)
	}
	if err := runError(long+" You are not signed in.", false); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("runError(late sign-in) = %v, want vault.ErrLocked", err)
	}
	if err := runError("session expired", true); err == nil || errors.Is(err, vault.ErrLocked) || err.Error() != "op failed: session expired." {
		t.Errorf("runError(service token) = %v, want non-locked op error", err)
	}
}

func vaultFixture(t *testing.T, script string, configure func(*config.Config)) vault.Manager {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(onepasswordconfig.DefaultTokenEnv, "")
	t.Setenv("OP_SESSION_ABC", "")
	op := filepath.Join(dir, "op")
	if err := os.WriteFile(op, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(dir, "icebath"))
	secretsconfig.Register(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(onepasswordconfig.VaultBinary, op); err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(cfg)
	}
	return open(cfg)
}

func TestUnlockKeepsTheSessionTokenOffTheCommandLine(t *testing.T) {
	script := `#!/bin/sh
if [ "$1" = "signin" ]; then
	case " $* " in
		*" --raw "*) echo "unexpected --raw flag" >&2; exit 1 ;;
	esac
	IFS= read -r pw
	if [ "$pw" != "master" ]; then
		echo "wrong password" >&2
		exit 1
	fi
	printf '# sign in note\n# export hint\n# end\nexport OP_SESSION_ABC="tok"\n'
	exit 0
fi
case " $* " in
	*" tok "*|*" --session "*) echo "session token passed on argv" >&2; exit 1 ;;
esac
if [ "$OP_SESSION_ABC" != "tok" ]; then
	echo "not signed in" >&2
	exit 1
fi
if [ "$1" = "whoami" ]; then
	printf '{}\n'
	exit 0
fi
if [ "$1" = "item" ]; then
	printf '[]\n'
	exit 0
fi
exit 1
`
	m := vaultFixture(t, script, nil)
	session, err := m.Unlock(t.Context(), "master")
	if err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}
	if session != "OP_SESSION_ABC=tok" {
		t.Fatalf("Unlock() session = %q, want %q", session, "OP_SESSION_ABC=tok")
	}
	if _, err := m.Items(t.Context(), session); err != nil {
		t.Fatalf("Items() error = %v", err)
	}
}

func TestIssuedReadsTheSessionVariableOpPrints(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "POSIX export", in: `export OP_SESSION_ABC="tok"`, want: "OP_SESSION_ABC=tok"},
		{name: "PowerShell env", in: `$env:OP_SESSION_ABC="tok"`, want: "OP_SESSION_ABC=tok"},
		{name: "PowerShell spaced single quote", in: `$Env:OP_SESSION_ABC = 'tok'`, want: "OP_SESSION_ABC=tok"},
		{name: "fish set", in: `set -gx OP_SESSION_ABC "tok"`, want: "OP_SESSION_ABC=tok"},
		{name: "cmd set", in: `set OP_SESSION_ABC=tok`, want: "OP_SESSION_ABC=tok"},
		{name: "comment only", in: `# OP_SESSION_ABC is described here`, want: ""},
		{name: "empty", in: "", want: ""},
		{name: "two variables returns first", in: "export OP_SESSION_ONE=\"first\"\nexport OP_SESSION_TWO=\"second\"\n", want: "OP_SESSION_ONE=first"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := issued(tc.in); got != tc.want {
				t.Fatalf("issued(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestUnlockWithoutASessionVariableUsesTheSignInOpAlreadyHas(t *testing.T) {
	script := `#!/bin/sh
if env | grep -q '^OP_SESSION_'; then
	echo "unexpected OP_SESSION env var" >&2
	exit 1
fi
case "$1" in
	signin) exit 0 ;;
	whoami) printf '{}\n'; exit 0 ;;
	item) printf '[]\n'; exit 0 ;;
esac
exit 1
`
	m := vaultFixture(t, script, nil)
	session, err := m.Unlock(t.Context(), "master")
	if err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}
	if session != "app" {
		t.Fatalf("Unlock() session = %q, want %q", session, "app")
	}
	if _, err := m.Items(t.Context(), "app"); err != nil {
		t.Fatalf("Items(app) error = %v", err)
	}
}

func TestUnlockReportsAFailedCheckAsAnUnlockFailure(t *testing.T) {
	t.Run("whoami error detail is preserved", func(t *testing.T) {
		script := `#!/bin/sh
if [ "$1" = "signin" ]; then
	printf 'export OP_SESSION_ABC="tok"\n'
	exit 0
fi
if [ "$1" = "whoami" ]; then
	echo "session expired" >&2
	exit 1
fi
exit 1
`
		m := vaultFixture(t, script, nil)
		_, err := m.Unlock(t.Context(), "master")
		if err == nil {
			t.Fatal("Unlock() succeeded, want error")
		}
		if err.Error() != "1Password did not unlock: session expired." {
			t.Fatalf("Unlock() error = %q, want %q", err.Error(), "1Password did not unlock: session expired.")
		}
		if errors.Is(err, vault.ErrLocked) {
			t.Fatal("Unlock() error matched vault.ErrLocked, want unlock error")
		}
	})

	t.Run("empty signin and empty whoami stderr reports missing token", func(t *testing.T) {
		script := `#!/bin/sh
if [ "$1" = "signin" ]; then
	exit 0
fi
exit 1
`
		m := vaultFixture(t, script, nil)
		_, err := m.Unlock(t.Context(), "master")
		if err == nil {
			t.Fatal("Unlock() succeeded, want error")
		}
		want := "1Password did not unlock: op did not return a session token."
		if err.Error() != want {
			t.Fatalf("Unlock() error = %q, want %q", err.Error(), want)
		}
		if errors.Is(err, vault.ErrLocked) {
			t.Fatal("Unlock() error matched vault.ErrLocked, want unlock error")
		}
	})
}

func TestCommandsWithAnUnreadableSessionAreLocked(t *testing.T) {
	record := filepath.Join(t.TempDir(), "calls.log")
	script := "#!/bin/sh\necho called >> \"" + record + "\"\nexit 0\n"
	m := vaultFixture(t, script, nil)

	for _, bad := range []string{"", "tok", "OP_SESSION_ABC=", "OTHER=tok"} {
		if _, err := m.Items(t.Context(), bad); !errors.Is(err, vault.ErrLocked) {
			t.Fatalf("Items(%q) error = %v, want vault.ErrLocked", bad, err)
		}
	}
	if data, err := os.ReadFile(record); err == nil && len(data) > 0 {
		t.Fatalf("op was invoked for invalid sessions: %q", string(data))
	}
}

func TestTheAccountStaysOnTheCommandLine(t *testing.T) {
	script := `#!/bin/sh
case " $* " in
	*" --account acct "*) ;;
	*) echo "missing --account acct" >&2; exit 1 ;;
esac
if [ "$1" = "signin" ]; then
	printf 'export OP_SESSION_ABC="tok"\n'
	exit 0
fi
if [ "$OP_SESSION_ABC" != "tok" ]; then
	echo "not signed in" >&2
	exit 1
fi
case "$1" in
	whoami) printf '{}\n'; exit 0 ;;
	item) printf '[]\n'; exit 0 ;;
esac
exit 1
`
	m := vaultFixture(t, script, func(cfg *config.Config) {
		if err := cfg.Set(onepasswordconfig.VaultAccount, "acct"); err != nil {
			t.Fatal(err)
		}
	})
	session, err := m.Unlock(t.Context(), "master")
	if err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}
	if _, err := m.Items(t.Context(), session); err != nil {
		t.Fatalf("Items() error = %v", err)
	}
}
