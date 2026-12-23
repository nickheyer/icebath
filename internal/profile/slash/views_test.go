package slash

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// TestProfileChangesRunOnlyFromAClient verifies that /profiles creates, shows, makes the start profile, renames and deletes a profile
// for an icebath client, refuses each change from a chat, and answers a verb given the wrong number of words with its usage.
func TestProfileChangesRunOnlyFromAClient(t *testing.T) {
	cfg, pr := testProfiles(t)
	command := registered(t, cfg, commands{profiles: pr, told: quiet{}})
	run := func(platform, argument string) (string, error) {
		t.Helper()
		return command("profiles")(t.Context(), &slash.Call{Argument: argument, Config: cfg, Platform: platform})
	}
	if said, err := run("telegram", "create fresh"); err == nil ||
		err.Error() != "/profiles create changes the profiles of this server, so it runs only from an icebath client." {
		t.Fatalf("/profiles create from a chat = (%q, %v), want the refusal", said, err)
	}
	if pr.Exists("fresh") {
		t.Fatal("a refused /profiles create made the profile")
	}
	said, err := run("", "create fresh")
	if err != nil || !strings.HasPrefix(said, "Created profile fresh in ") {
		t.Fatalf("/profiles create fresh = (%q, %v), want it created", said, err)
	}
	if said, err := run("", "start fresh"); err != nil || !strings.HasPrefix(said, "Profile fresh is the start profile now") {
		t.Fatalf("/profiles start fresh = (%q, %v)", said, err)
	}
	if said, err := run("", "show fresh"); err != nil || !strings.HasPrefix(said, "Profile fresh.\nIt is the start profile") {
		t.Fatalf("/profiles show fresh = (%q, %v), want the start profile shown", said, err)
	}
	if said, err := run("", "rename fresh renamed"); err != nil || !strings.HasPrefix(said, "Renamed profile fresh to renamed.") {
		t.Fatalf("/profiles rename = (%q, %v)", said, err)
	}
	if said, err := run("telegram", "delete renamed"); err == nil {
		t.Fatalf("/profiles delete from a chat = %q, want a refusal", said)
	}
	if said, err := run("", "delete renamed"); err != nil || !strings.HasPrefix(said, "Deleted profile renamed.") {
		t.Fatalf("/profiles delete = (%q, %v)", said, err)
	}
	if pr.Exists("renamed") {
		t.Fatal("/profiles delete left the profile")
	}
	if said, err := run("", "create"); err != nil || !strings.Contains(said, "/profiles create takes one word.") {
		t.Fatalf("/profiles create without a name = (%q, %v), want the usage answer", said, err)
	}
	if said, err := run("telegram", ""); err != nil || !strings.HasPrefix(said, "Profiles: ") {
		t.Fatalf("/profiles from a chat = (%q, %v), want the list", said, err)
	}
}

// TestExportSaveWritesOnTheServersComputer verifies that /export save writes the archive into the export folder of the settings folder,
// readable by its owner alone, hands it to a chat as a file, and refuses a client that is not on the server's computer.
func TestExportSaveWritesOnTheServersComputer(t *testing.T) {
	cfg, pr := testProfiles(t)
	export := registered(t, cfg, commands{profiles: pr, told: quiet{}})("export")
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "notes.md"), []byte("Work notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if said, err := export(t.Context(), &slash.Call{Argument: "save work", Config: cfg}); err == nil ||
		!strings.Contains(err.Error(), "ProfileService.Export") {
		t.Fatalf("/export save from a client elsewhere = (%q, %v), want the refusal that names ProfileService.Export", said, err)
	}
	said, err := export(t.Context(), &slash.Call{Argument: "save @work", Config: cfg, Platform: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	head, media, found := strings.Cut(said, "\nMEDIA:")
	path := strings.Trim(media, "\"'`")
	if !found || !strings.HasPrefix(head, "Saved the archive of profile work to ") || !strings.HasSuffix(path, ".tar.gz") {
		t.Fatalf("/export save from a chat = %q, want the saved path and a MEDIA line", said)
	}
	if want := filepath.Join(cfg.Dir(), "profile-exports"); filepath.Dir(path) != want {
		t.Fatalf("archive saved in %s, want %s", filepath.Dir(path), want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestLaunchersListsWritesAndRemoves verifies that /launchers writes a launcher for a profile, lists it, removes it by its name, and
// refuses a chat.
func TestLaunchersListsWritesAndRemoves(t *testing.T) {
	cfg, pr := testProfiles(t)
	t.Setenv("PREFIX", "")
	launchers := registered(t, cfg, commands{profiles: pr, told: quiet{}})("launchers")
	run := func(platform, argument string) (string, error) {
		t.Helper()
		return launchers(t.Context(), &slash.Call{Argument: argument, Config: cfg, Platform: platform})
	}
	if said, err := run("telegram", "add work"); err == nil {
		t.Fatalf("/launchers add from a chat = %q, want a refusal", said)
	}
	if said, err := run("", "add work icebath-launcher-test"); err != nil ||
		!strings.HasPrefix(said, "Launcher icebath-launcher-test now starts the icebath server on the profile work.") {
		t.Fatalf("/launchers add = (%q, %v)", said, err)
	}
	if said, err := run("", ""); err != nil || !strings.Contains(said, "icebath-launcher-test starts the server on work, at ") {
		t.Fatalf("/launchers = (%q, %v), want the launcher listed", said, err)
	}
	if said, err := run("", "remove icebath-launcher-test"); err != nil || said != "Removed the launcher icebath-launcher-test." {
		t.Fatalf("/launchers remove = (%q, %v)", said, err)
	}
	if said, err := run("", "remove icebath-launcher-test"); err == nil {
		t.Fatalf("/launchers remove of a launcher that is gone = %q, want a refusal", said)
	}
}

// registered returns a function that gives the run of a command of c as the registry gives it, which holds the command's rules (Who).
// A request with no connection behind it, such as a test's, is a client away from the server's computer.
func registered(t *testing.T, cfg *config.Config, c commands) func(name string) func(ctx context.Context, call *slash.Call) (string, error) {
	t.Helper()
	registry := slash.New()
	registry.Register(c)
	return func(name string) func(ctx context.Context, call *slash.Call) (string, error) {
		t.Helper()
		found, _, ok := registry.Command(cfg, "/"+name)
		if !ok {
			t.Fatalf("/%s is not registered", name)
		}
		return found.Run
	}
}

// quiet is a status registrant that reports nothing.
type quiet struct{}

func (quiet) Sections(context.Context, status.Ask) []status.Section { return nil }

func testProfiles(t *testing.T) (*config.Config, *profile.Profiles) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pr := profile.New(cfg)
	t.Cleanup(func() { _ = pr.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	return cfg, pr
}

// TestExportDescribesWithoutBuilding verifies that /export answers for an existing profile without building its archive, which reads
// every file of the profile folder, and refuses a profile that does not exist or a name that is no profile name.
func TestExportDescribesWithoutBuilding(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	cfg, pr := testProfiles(t)
	// A file nobody may read makes building the archive fail, so an answer proves the archive was not built.
	unreadable := filepath.Join(cfg.ProfileDir("work"), "notes.txt")
	if err := os.WriteFile(unreadable, []byte("kept"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pr.Export("work"); err == nil {
		t.Fatal("Export(work) built an archive of a folder with an unreadable file, so the test proves nothing")
	}
	c := commands{profiles: pr, told: quiet{}}
	export := func(argument string) (string, error) {
		call := &slash.Call{Argument: argument, Config: cfg}
		return c.export(t.Context(), call)
	}
	said, err := export("@work")
	if err != nil {
		t.Fatalf("/export @work = %v, want an answer that does not build the archive", err)
	}
	if !strings.Contains(said, "Profile work ") {
		t.Errorf("/export @work = %q, want it to name the profile", said)
	}
	if said, err := export("WORK"); err != nil || !strings.Contains(said, "Profile work ") {
		t.Errorf("/export WORK = (%q, %v), want the canonical profile work", said, err)
	}
	if said, err := export(""); err != nil || !strings.Contains(said, "Profile "+profile.Default+" ") {
		t.Errorf("/export = (%q, %v), want the caller's own profile", said, err)
	}
	for _, argument := range []string{"@nosuch", "../work", "@a/b"} {
		if said, err := export(argument); err == nil {
			t.Errorf("/export %s = %q, want a refusal", argument, said)
		}
	}
}

// TestProfilesListsEveryProfileTheConnectionReaches verifies the text answer of /profiles.
func TestProfilesListsEveryProfileTheConnectionReaches(t *testing.T) {
	cfg, pr := testProfiles(t)
	c := commands{profiles: pr, told: quiet{}}
	said, err := c.listed(t.Context(), &slash.Call{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Profiles: " + profile.Default + " [active], work."; said != want {
		t.Errorf("/profiles = %q, want %q", said, want)
	}
}
