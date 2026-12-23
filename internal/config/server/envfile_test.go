package server

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// keysFixture loads a profile with a secret setting that reads a keys file variable, and returns the service with the credential
// hooks it calls.
func keysFixture(t *testing.T) (*service, *config.Config, *keeper) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("NET_API_KEY", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Network", Settings: []config.Setting{
		{Key: "net.key", Title: "Key", Default: "", Secret: true, Env: []string{"NET_API_KEY"}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	hooks := &keeper{}
	return &service{config: cfg, providers: &provider.Registry{}, credentials: hooks}, cfg, hooks
}

// TestTheKeysFileIsReadAndWrittenAsText verifies Read, Write and Seed of the profile .env file: Seed creates it empty, Read masks the
// value of each secret variable and keeps references, a masked value sent back keeps the stored secret, Write answers how many
// variables it added, changed or removed, and a variable that controls how icebath starts is refused with nothing written.
func TestTheKeysFileIsReadAndWrittenAsText(t *testing.T) {
	s, cfg, hooks := keysFixture(t)
	ctx := context.Background()
	path := cfg.EnvPath()
	files, err := s.Files(ctx, &configv1.FilesRequest{})
	if err != nil || files.GetEnv() != path || files.GetEnvExists() {
		t.Fatalf("Files = %+v, %v, want the keys file at %s, not created yet", files, err, path)
	}
	seeded, err := s.Seed(ctx, &configv1.SeedRequest{Path: path})
	if err != nil || !seeded.GetSeeded() {
		t.Fatalf("Seed = %+v, %v, want the keys file created", seeded, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 {
		t.Fatalf("seeded keys file = %v, %v, want it empty", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("seeded keys file mode = %v, want 0600", info.Mode().Perm())
	}
	if again, err := s.Seed(ctx, &configv1.SeedRequest{Path: path}); err != nil || again.GetSeeded() {
		t.Errorf("Seed of an existing keys file = %+v, %v, want nothing created", again, err)
	}
	text := "NET_API_KEY=a-stored-secret-value\nNET_PLAIN=hello\nGREETING=${NET_PLAIN}\n"
	written, err := s.Write(ctx, &configv1.WriteRequest{Path: path, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	if written.GetProblem() != "" || written.GetChanged() != 3 ||
		!slices.Equal(written.GetChangedNames(), []string{"GREETING", "NET_API_KEY", "NET_PLAIN"}) {
		t.Fatalf("Write = %+v, want three variables added", written)
	}
	if !slices.Contains(hooks.saved, "NET_API_KEY") {
		t.Errorf("credential hooks were handed %v, want the key", hooks.saved)
	}
	read, err := s.Read(ctx, &configv1.ReadRequest{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	want := "NET_API_KEY=" + config.Hidden + "\nNET_PLAIN=hello\nGREETING=${NET_PLAIN}\n"
	if !read.GetExists() || read.GetText() != want {
		t.Fatalf("Read = %q, want %q", read.GetText(), want)
	}
	// The masked text sent back with one change keeps the stored secret and changes the one variable.
	changed, err := s.Write(ctx, &configv1.WriteRequest{Path: path, Text: strings.Replace(read.GetText(), "hello", "bye", 1)})
	if err != nil {
		t.Fatal(err)
	}
	if changed.GetChanged() != 1 || !slices.Equal(changed.GetChangedNames(), []string{"NET_PLAIN"}) {
		t.Errorf("Write of one change = %+v, want NET_PLAIN alone", changed)
	}
	if env := cfg.Dotenv(); env["NET_API_KEY"] != "a-stored-secret-value" || env["NET_PLAIN"] != "bye" {
		t.Errorf("keys file holds %v, want the stored secret kept and NET_PLAIN changed", env)
	}
	// A line that is no assignment is said, and a removed variable counts as a change.
	removed, err := s.Write(ctx, &configv1.WriteRequest{Path: path, Text: "NET_API_KEY=" + config.Hidden + "\nnot an assignment\n"})
	if err != nil {
		t.Fatal(err)
	}
	if removed.GetChanged() != 2 || !slices.Equal(removed.GetChangedNames(), []string{"GREETING", "NET_PLAIN"}) ||
		removed.GetProblem() == "" {
		t.Errorf("Write that removes two variables = %+v, want both counted and the bad line said", removed)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Write(ctx, &configv1.WriteRequest{Path: path, Text: string(before) + config.HomeVariable + "=/elsewhere\n"})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), config.HomeVariable) {
		t.Fatalf("Write of a launch variable = %v, want it refused", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("a refused Write changed the keys file to %q", after)
	}
	if _, err := s.Read(ctx, &configv1.ReadRequest{Path: filepath.Join(filepath.Dir(path), "other.env")}); connect.CodeOf(err) !=
		connect.CodePermissionDenied {
		t.Errorf("Read of a file that is not the profile's = %v, want CodePermissionDenied", err)
	}
}
