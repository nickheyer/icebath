package tools

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// The terminal tools over a host of the test's own, with the default profile in use and no sudo password configured
func sudoing(t *testing.T) (*registrant, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("SUDO_PASSWORD", "")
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
	// The passwords a test pipes stay published for the profile in the process, so no later test reads output masked by them
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	return &registrant{host: host, config: cfg, tools: &tools.Registry{}, hooks: points}, cfg
}

// A terminal call of the session, made where nobody can be asked anything
func calling(cfg *config.Config, session string) *tools.Call {
	return &tools.Call{Name: Terminal, SessionID: session, Env: &tools.Env{Config: cfg}}
}

// The stdin a command was given as a test failure names it
func piped(stdin *string) string {
	if stdin == nil {
		return "no stdin"
	}
	return strconv.Quote(*stdin)
}

// TestPipedPasswordIsMaskedForItsProfileOnly checks the upstream case of a configured password: the line piped to sudo is that password,
// its profile's output masks it from then on, a publish of the secret sources that applies nothing keeps it masked, and the output of
// another profile keeps it as it is
func TestPipedPasswordIsMaskedForItsProfileOnly(t *testing.T) {
	r, cfg := sudoing(t)
	const password = "Configured-env-sudo-pw"
	t.Setenv("SUDO_PASSWORD", password)
	command, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "sudo true")
	if command != "sudo -S -p '' true" || stdin == nil || *stdin != password+"\n" {
		t.Fatalf("sudo true runs as %q with %s", command, piped(stdin))
	}
	redact.Publish(cfg.Profile(), redact.SourcesOrigin, map[string]string{}, redact.Least)
	want := "leftover: " + redact.SourceMark
	if got := terminal.Exact(cfg.Profile(), "leftover: "+password); got != want {
		t.Errorf("a cut site of the profile reads the leftover line as %q, want %q", got, want)
	}
	if got := redact.Text(cfg.Profile(), "leftover: "+password, redact.Mode{}); got != want {
		t.Errorf("the profile's output reads the leftover line as %q, want %q", got, want)
	}
	if got := terminal.Exact("work", password); got != password {
		t.Errorf("the output of another profile reads %q", got)
	}
}

// TestShortTypedPasswordIsMaskedWithoutLoweringTheSourceFloor checks the upstream cases of a password the user typed for the session that
// is shorter than the 8 characters a secret source needs: it is masked once it is piped, and a 7 character source value published after it
// is still too short to be masked
func TestShortTypedPasswordIsMaskedWithoutLoweringTheSourceFloor(t *testing.T) {
	r, cfg := sudoing(t)
	for _, typed := range []string{"hunter2", "t00r!"} {
		r.host.SetSudoPassword(cfg, "s1", typed)
		if _, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "sudo true; cat"); stdin == nil || *stdin != typed+"\n" {
			t.Fatalf("the typed password %q is piped as %s", typed, piped(stdin))
		}
		redact.Publish(cfg.Profile(), "short-source-test", map[string]string{"API_TOKEN": "abc1234"}, redact.Least)
		if got, want := terminal.Exact(cfg.Profile(), typed+"\nabc1234"), redact.SourceMark+"\nabc1234"; got != want {
			t.Errorf("the leftover line of %q and a short source value read %q, want %q", typed, got, want)
		}
	}
}

// TestPasswordIsPublishedOnlyWhenPiped checks that the password the session keeps is published at the pipe and nowhere else: a command
// that runs no sudo is left as it is, gets no stdin, and leaves the profile's output unmasked
func TestPasswordIsPublishedOnlyWhenPiped(t *testing.T) {
	r, cfg := sudoing(t)
	const kept = "Kept-but-never-piped"
	r.host.SetSudoPassword(cfg, "s1", kept)
	if command, stdin := r.sudo(context.Background(), calling(cfg, "s1"), nil, "echo sudo"); command != "echo sudo" || stdin != nil {
		t.Fatalf("echo sudo runs as %q with %s", command, piped(stdin))
	}
	if got := terminal.Exact(cfg.Profile(), kept); got != kept {
		t.Errorf("a password never piped is masked as %q", got)
	}
}

// TestRejectionHiddenByTheMaskStillCounts checks the upstream cases of a rejected password that is a word of sudo's own message. The mask
// takes the word out of the output, so where the masked output no longer reads as a rejection, the output alone neither reports sudo
// turning the password down nor forgets it. The message the capture saw in the raw output does both, and the output returned stays the
// masked one with the note after it
func TestRejectionHiddenByTheMaskStillCounts(t *testing.T) {
	r, cfg := sudoing(t)
	for _, c := range []struct {
		password, rejection string
		// Whether the masked output no longer holds a word of the rejection a reader of it needs
		hidden bool
	}{
		{"sudo", "sudo: 3 incorrect password attempts", true},
		{"attempt", "sudo: 1 incorrect password attempt", true},
		{"authentication", "sudo-rs: Incorrect authentication attempt", true},
		{"sorry", "[sudo] password for alice: Sorry, try again.", false},
	} {
		// Each case holds its own password alone, as a password an earlier case published, such as sudo, would mask a word of this one's
		redact.Forget(cfg.Profile())
		r.host.SetSudoPassword(cfg, "s1", c.password)
		terminal.PublishSudo(cfg.Profile(), c.password)
		masked := terminal.Exact(cfg.Profile(), c.rejection)
		if c.hidden {
			if strings.Contains(masked, c.password) {
				t.Fatalf("the mask left %q in %q", c.password, masked)
			}
			_, failed, cleared := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, nil)
			if failed || cleared || r.host.SudoPassword(cfg, "s1") != c.password {
				t.Fatalf("the masked output %q alone reads as a rejection of %q: failed %v, cleared %v", masked, c.password, failed, cleared)
			}
		}
		output, failed, cleared := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, []string{c.rejection})
		if !failed || !cleared {
			t.Errorf("the rejection of %q seen before the mask gives failed %v and cleared %v", c.password, failed, cleared)
		}
		if kept := r.host.SudoPassword(cfg, "s1"); kept != "" {
			t.Errorf("the session keeps the rejected password %q", kept)
		}
		if !strings.HasPrefix(output, masked) || !strings.Contains(output[len(masked):], "the cached password was cleared") ||
			c.hidden && strings.Contains(output, c.rejection) {
			t.Errorf("the output for the rejection of %q is %q, want the masked %q and the note", c.password, output, masked)
		}
	}
}

// TestHeadlessMessageHiddenByTheMaskStillGetsTheTip checks that sudo's message of a password it could not ask for counts when the mask took
// a word of it out of the output: the message the capture saw in the raw output brings the tip, and the output alone does not
func TestHeadlessMessageHiddenByTheMaskStillGetsTheTip(t *testing.T) {
	r, cfg := sudoing(t)
	const message = "sudo: a terminal is required to read the password"
	terminal.PublishSudo(cfg.Profile(), "terminal")
	masked := terminal.Exact(cfg.Profile(), message)
	const tip = "or run the command without sudo."
	if output, _, _ := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, nil); output != masked {
		t.Fatalf("the masked output %q alone became %q", masked, output)
	}
	output, _, _ := r.sudoNotes(calling(cfg, "s1"), "sudo true", masked, []string{message})
	if !strings.HasPrefix(output, masked) || !strings.HasSuffix(output, tip) || strings.Contains(output, message) {
		t.Errorf("the output with the message seen before the mask is %q, want the masked %q and the tip", output, masked)
	}
}
