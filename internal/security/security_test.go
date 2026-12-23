package security

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityconfig "github.com/lotekrelay/icebath/v2/internal/security/config"
)

// audited returns a security audit of a fresh settings folder with two profiles, a check about the server's computer that reports one
// finding, and a check of the profile's own settings whose finding names its fix as a slash command and a setting.
func audited(t *testing.T) (*config.Config, *Security) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	audit := New(cfg)
	audit.Register(Checks{
		{Name: "test.host", Title: "This computer", Global: true, Run: func(context.Context, *config.Config) ([]Finding, error) {
			return []Finding{{Key: "folder", Severity: High, Title: "A folder others can change", Fix: "Let only you write to it."}}, nil
		}},
		{Name: "test.own", Title: "Profile settings", Run: func(context.Context, *config.Config) ([]Finding, error) {
			return []Finding{{Severity: Medium, Title: "A risky setting", Fix: "Turn off test.risky with /settings test.risky.",
				Slash: "/settings test.risky", Setting: "test.risky"}}, nil
		}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, audit
}

// TestADismissalIsKeptWhereItsFindingLives verifies that a finding of a check about the server's computer is dismissed for every
// profile and a finding of the profile's own check for that profile alone, that restoring takes a dismissal away, and that a finding
// carries the slash command and the setting that fix it into the report.
func TestADismissalIsKeptWhereItsFindingLives(t *testing.T) {
	cfg, audit := audited(t)
	ctx := context.Background()
	work := cfg.In("work")
	for _, profile := range []*config.Config{cfg, work} {
		if _, err := audit.Audit(ctx, profile, Audit{Offline: true}); err != nil {
			t.Fatal(err)
		}
	}
	report, err := audit.Dismiss(cfg, []string{"test.host/folder", " test.own "}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, found := range report.Findings {
		if found.Check == "test.own" && (found.Slash != "/settings test.risky" || found.Setting != "test.risky") {
			t.Errorf("finding %s = %+v, want its slash command and setting", found.ID, found)
		}
		if (found.ID == "test.host/folder" || found.ID == "test.own") && !found.Dismissed {
			t.Errorf("finding %s is not dismissed in the profile that dismissed it", found.ID)
		}
	}
	if got := cfg.GetStringSlice(securityconfig.HostDismissed); !slices.Equal(got, []string{"test.host/folder"}) {
		t.Errorf("%s = %v, want the finding about this computer", securityconfig.HostDismissed, got)
	}
	if got := cfg.GetStringSlice(securityconfig.Dismissed); !slices.Equal(got, []string{"test.own"}) {
		t.Errorf("%s = %v, want the finding of the profile's own check", securityconfig.Dismissed, got)
	}
	other, ok := audit.Last(work)
	if !ok {
		t.Fatal("the work profile has no report")
	}
	for _, found := range other.Findings {
		if want := found.ID == "test.host/folder"; found.Dismissed != want {
			t.Errorf("finding %s in the work profile dismissed = %t, want %t", found.ID, found.Dismissed, want)
		}
	}
	if _, err := audit.Dismiss(work, []string{"test.host/folder"}, true); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetStringSlice(securityconfig.HostDismissed); len(got) != 0 {
		t.Errorf("%s after a restore in another profile = %v, want it restored everywhere", securityconfig.HostDismissed, got)
	}
}

// TestADismissalNamesAFindingACheckReports verifies that an identifier no registered check reports is refused with a sentence and
// that nothing is dismissed.
func TestADismissalNamesAFindingACheckReports(t *testing.T) {
	cfg, audit := audited(t)
	_, err := audit.Dismiss(cfg, []string{"test.own", "nothing.here/at-all"}, false)
	if _, unknown := errors.AsType[*UnknownError](err); !unknown {
		t.Fatalf("Dismiss of an unknown finding = %v, want UnknownError", err)
	}
	if got := Dismissed(cfg); len(got) != 0 {
		t.Fatalf("dismissed after the refusal = %v, want nothing", got)
	}
	if _, err := audit.Dismiss(cfg, []string{"nothing.here/at-all"}, true); err != nil {
		t.Fatalf("restoring an identifier no check reports = %v, want it removed quietly", err)
	}
}
