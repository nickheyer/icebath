package tools

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// sudoing creates a test registrant with default profile config and no configured sudo password.
func sudoing(t *testing.T) (*registrant, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	// An exported empty SUDO_PASSWORD is a configured empty password (one empty line per sudo), so the variable is removed
	// entirely; t.Setenv restores it after the test.
	t.Setenv("SUDO_PASSWORD", "")
	os.Unsetenv("SUDO_PASSWORD")
	cfg := config.New(dir)
	points := hooks.New(cfg)
	host := terminal.New(cfg, points)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// Clear published passwords for the profile so subsequent tests are unaffected.
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	return &registrant{host: host, config: cfg, skills: &skills.Registry{}, tools: &tools.Registry{}, hooks: points}, cfg
}

// calling constructs a headless terminal call with no clarification handler.
func calling(cfg *config.Config, session string) *tools.Call {
	return &tools.Call{Name: Terminal, SessionID: session, Env: &tools.Env{Config: cfg}}
}

// piped formats stdin for test failure messages.
func piped(stdin *string) string {
	if stdin == nil {
		return "no stdin"
	}
	return strconv.Quote(*stdin)
}

// TestPipedPasswordIsMaskedForItsProfileOnly verifies that a configured sudo password is piped
// and redacted within its own profile without affecting other profiles.
func TestPipedPasswordIsMaskedForItsProfileOnly(t *testing.T) {
	r, cfg := sudoing(t)
	const password = "Configured-env-sudo-pw"
	t.Setenv("SUDO_PASSWORD", password)
	command, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "sudo true")
	if command != "sudo -S -p '' true" || stdin == nil || *stdin != password+"\n" {
		t.Fatalf("sudo true gave %q with %s", command, piped(stdin))
	}
	redact.Publish(cfg.Profile(), redact.SourcesOrigin, map[string]string{}, redact.Least)
	want := "leftover: " + redact.SourceMark
	if got := terminal.Exact(cfg.Profile(), "leftover: "+password); got != want {
		t.Errorf("terminal.Exact = %q, want %q", got, want)
	}
	if got := redact.Text(cfg.Profile(), "leftover: "+password, redact.Mode{}); got != want {
		t.Errorf("redact.Text = %q, want %q", got, want)
	}
	if got := terminal.Exact("work", password); got != password {
		t.Errorf("other profile leaked redaction: %q", got)
	}
}

// TestShortTypedPasswordIsMaskedWithoutLoweringTheSourceFloor verifies that short session passwords
// are redacted without lowering the 8-character minimum length for other secret sources.
func TestShortTypedPasswordIsMaskedWithoutLoweringTheSourceFloor(t *testing.T) {
	r, cfg := sudoing(t)
	for _, typed := range []string{"hunter2", "t00r!"} {
		r.host.SetSudoPassword(cfg, "s1", typed)
		if _, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "sudo true; cat"); stdin == nil || *stdin != typed+"\n" {
			t.Fatalf("typed password %q was piped as %s", typed, piped(stdin))
		}
		redact.Publish(cfg.Profile(), "short-source-test", map[string]string{"API_TOKEN": "abc1234"}, redact.Least)
		if got, want := terminal.Exact(cfg.Profile(), typed+"\nabc1234"), redact.SourceMark+"\nabc1234"; got != want {
			t.Errorf("redacted(%q + short source) = %q, want %q", typed, got, want)
		}
	}
}

// TestPasswordIsPublishedOnlyWhenPiped verifies that a cached password is not registered for redaction unless sudo is invoked.
func TestPasswordIsPublishedOnlyWhenPiped(t *testing.T) {
	r, cfg := sudoing(t)
	const kept = "Kept-but-never-piped"
	r.host.SetSudoPassword(cfg, "s1", kept)
	if command, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "echo sudo"); command != "echo sudo" || stdin != nil {
		t.Fatalf("echo sudo gave %q with %s", command, piped(stdin))
	}
	if got := terminal.Exact(cfg.Profile(), kept); got != kept {
		t.Errorf("unpiped password was redacted as %q", got)
	}
}

// TestRejectionHiddenByTheMaskStillCounts verifies that pre-redaction sudo failure signals still
// clear the cached password when redaction obscures the error message.
func TestRejectionHiddenByTheMaskStillCounts(t *testing.T) {
	r, cfg := sudoing(t)
	for _, c := range []struct {
		password, rejection string
		// Whether redacting password obscures the rejection phrase.
		hidden bool
	}{
		{"sudo", "sudo: 3 incorrect password attempts", true},
		{"attempt", "sudo: 1 incorrect password attempt", true},
		{"authentication", "sudo-rs: Incorrect authentication attempt", true},
		{"sorry", "[sudo] password for alice: Sorry, try again.", false},
	} {
		// Isolate each case so prior passwords (such as "sudo") do not mask subsequent rejections.
		redact.Forget(cfg.Profile())
		r.host.SetSudoPassword(cfg, "s1", c.password)
		terminal.PublishSudo(cfg.Profile(), c.password)
		masked := terminal.Exact(cfg.Profile(), c.rejection)
		if c.hidden {
			if strings.Contains(masked, c.password) {
				t.Fatalf("redaction left %q in %q", c.password, masked)
			}
			_, failed, cleared := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, nil)
			if failed || cleared || r.host.SudoPassword(cfg, "s1") != c.password {
				t.Fatalf("redacted output %q alone detected rejection of %q: failed=%v cleared=%v", masked, c.password, failed, cleared)
			}
		}
		output, failed, cleared := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, []string{c.rejection})
		if !failed || !cleared {
			t.Errorf("rejection of %q gave failed=%v cleared=%v", c.password, failed, cleared)
		}
		if kept := r.host.SudoPassword(cfg, "s1"); kept != "" {
			t.Errorf("session retained rejected password %q", kept)
		}
		if !strings.HasPrefix(output, masked) || !strings.Contains(output[len(masked):], "the cached password was cleared") ||
			c.hidden && strings.Contains(output, c.rejection) {
			t.Errorf("output for %q was %q, want redacted %q + clear notice", c.password, output, masked)
		}
	}
}

// TestHeadlessMessageHiddenByTheMaskStillGetsTheTip verifies that pre-redaction headless sudo signals
// append the headless tip even when redaction obscures the error message.
func TestHeadlessMessageHiddenByTheMaskStillGetsTheTip(t *testing.T) {
	r, cfg := sudoing(t)
	const message = "sudo: a terminal is required to read the password"
	terminal.PublishSudo(cfg.Profile(), "terminal")
	masked := terminal.Exact(cfg.Profile(), message)
	const tip = "or run the command without sudo."
	if output, _, _ := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, nil); output != masked {
		t.Fatalf("redacted output %q alone changed to %q", masked, output)
	}
	output, _, _ := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, []string{message})
	if !strings.HasPrefix(output, masked) || !strings.HasSuffix(output, tip) || strings.Contains(output, message) {
		t.Errorf("output with signal was %q, want redacted %q + tip", output, masked)
	}
}
