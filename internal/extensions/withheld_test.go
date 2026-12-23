package extensions

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/anypb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Test terminal backend supplying SAMPLE_HANDED to child commands.
type handing struct{}

func (handing) Backends() []terminal.Backend { return nil }

func (handing) Supplies(*config.Config) map[string]string {
	return map[string]string{"SAMPLE_HANDED": "handed"}
}

// installAt writes a manifest into a named directory under the profile's extensions folder.
func installAt(t *testing.T, cfg *config.Config, name, manifest string) {
	t.Helper()
	dir := filepath.Join(Folder(cfg), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCommandsGoWithoutWhatExtensionsKeep verifies that private-kind extension variables and private/secret settings are withheld
// from child commands and passthrough lists while remaining readable by the extension through the host, and are released on removal.
func TestCommandsGoWithoutWhatExtensionsKeep(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	tm.Register(handing{})
	h := New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	// Register two private kinds (granted chat app and unrestricted web backend) and one non-private tool kind.
	h.Register(Parts{Take: []Kind{{Noun: "chat app", Spec: &protocolv1.ChatApp{}, Grant: "chats", Private: true},
		{Noun: "web backend", Spec: &protocolv1.WebBackend{}, Private: true}, {Noun: "tool", Spec: &protocolv1.Tool{}}}})
	// Register a non-secret, non-private built-in setting with an env var that stays exposed to commands.
	cfg.Register(config.Sections{{Key: "sampled", Title: "Sampled", Settings: []config.Setting{
		{Key: "sampled.project", Title: "Project", Default: "", Env: []string{"SAMPLE_SHARED_PROJECT"}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		tm.Close()
		cfg.Close()
	})

	// Install a chat app extension, a web backend extension, and a tool extension with one explicit private var.
	installAt(t, cfg, "pigeon", `name: pigeon
title: Pigeon Post
needs: [PIGEON_TOKEN]
optional:
  - PIGEON_ROOST
  - name: PIGEON_CLI_HOME
    private: false
  - SAMPLE_SHARED_PROJECT
  - SAMPLE_HANDED
  - path
  - ICEBATH_EXTENSION_DATA
settings:
  - key: ring
    env: PIGEON_RING
  - key: loft
    env: [PIGEON_LOFT]
    private: false
  - key: seed
    type: secret
    env: PIGEON_SEED_KEY
    private: false
grants:
  kinds: [chats]
`)
	installAt(t, cfg, "crawler", `name: crawler
needs: [CRAWLER_TOKEN]
settings:
  - key: depth
    env: CRAWLER_DEPTH
`)
	installAt(t, cfg, "toolbox", `name: toolbox
needs: [TOOLBOX_TOKEN]
optional:
  - name: TOOLBOX_SERVICE_URL
    private: true
`)
	// Expect chat-app vars, secret setting vars, and explicit private vars to be withheld; public/explicit-open/non-private vars stay exposed.
	kept := []string{"PIGEON_TOKEN", "PIGEON_ROOST", "PIGEON_RING", "PIGEON_SEED_KEY", "TOOLBOX_SERVICE_URL"}
	open := map[string]string{"PIGEON_CLI_HOME": "value of PIGEON_CLI_HOME", "PIGEON_LOFT": "value of PIGEON_LOFT",
		"SAMPLE_SHARED_PROJECT": "value of SAMPLE_SHARED_PROJECT", "SAMPLE_HANDED": "handed", "TOOLBOX_TOKEN": "value of TOOLBOX_TOKEN",
		"CRAWLER_TOKEN": "value of CRAWLER_TOKEN", "CRAWLER_DEPTH": "value of CRAWLER_DEPTH"}
	for _, name := range slices.Concat(kept, slices.Collect(maps.Keys(open))) {
		t.Setenv(name, "value of "+name)
	}
	// Test both default passthrough and a passthrough list explicitly naming all extension variables.
	_, passthrough, _ := cfg.Setting(terminalconfig.EnvPassthrough)
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	listing := cfg.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: slices.Concat(kept, slices.Collect(maps.Keys(open)))}})

	// Withheld variables apply regardless of whether the chat app extension is enabled or disabled.
	want := []string{"PIGEON_RING", "PIGEON_ROOST", "PIGEON_SEED_KEY", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld while disabled = %q, want %q", got, want)
	}
	if err := h.Turn(cfg, "pigeon", true); err != nil {
		t.Fatal(err)
	}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld while enabled = %q, want %q", got, want)
	}
	absent := func(where string, got map[string]string, names []string) {
		t.Helper()
		for _, name := range names {
			if value, ok := got[name]; ok {
				t.Errorf("%s leaked withheld variable %s=%q", where, name, value)
			}
		}
	}
	holds := func(where string, got, values map[string]string) {
		t.Helper()
		for name, value := range values {
			if got[name] != value {
				t.Errorf("%s has %s=%q, want %q", where, name, got[name], value)
			}
		}
	}
	absent("command environment", tm.ChildEnv(cfg, nil), kept)
	holds("command environment", tm.ChildEnv(cfg, nil), open)
	passed := tm.Passthrough(listing)
	for _, name := range kept {
		if passed[name] {
			t.Errorf("passthrough list included withheld variable %s", name)
		}
	}
	for name := range open {
		if !passed[name] {
			t.Errorf("passthrough list omitted allowed variable %s", name)
		}
	}
	absent("command environment with passthrough", tm.ChildEnv(listing, nil), kept)
	holds("command environment with passthrough", tm.ChildEnv(listing, nil), open)
	absent("sandbox forwarded env", tm.Forwarded(listing), kept)
	holds("sandbox forwarded env", tm.Forwarded(listing), open)

	// Extension process environment omits withheld vars and injects ICEBATH_EXTENSION_*, while host GetEnv still returns them.
	pigeon, ok := h.Extension(cfg, "pigeon")
	if !ok {
		t.Fatal("pigeon extension not found")
	}
	guest := h.guest(cfg.Profile(), pigeon)
	data := filepath.Join(dir, "pigeon-data")
	environ := guest.environ(cfg, data)
	if !slices.Contains(environ, dataVariable+"="+data) || !slices.Contains(environ, nameVariable+"=pigeon") {
		t.Errorf("extension environment missing host vars: %q", environ)
	}
	if slices.ContainsFunc(environ, func(line string) bool { return strings.HasPrefix(line, "PIGEON_TOKEN=") }) {
		t.Error("extension child environment leaked PIGEON_TOKEN")
	}
	asked := &protocolv1.Frame{Body: &protocolv1.Frame_GetEnv{GetEnv: &protocolv1.GetEnv{Name: "PIGEON_TOKEN"}}}
	answer, err := guest.serve(context.Background(), asked)
	variable, isVariable := answer.(*protocolv1.Variable)
	if err != nil || !isVariable || !variable.GetSet() || variable.GetValue() != "value of PIGEON_TOKEN" {
		t.Errorf("host GetEnv(PIGEON_TOKEN) = (%v, %v), want value of PIGEON_TOKEN", answer, err)
	}

	// Offering a private kind (WebBackend) at runtime triggers withholding for crawler's declared variables.
	crawler, ok := h.Extension(cfg, "crawler")
	if !ok {
		t.Fatal("crawler extension not found")
	}
	spec, err := anypb.New(&protocolv1.WebBackend{})
	if err != nil {
		t.Fatal(err)
	}
	h.offer(crawler, []*protocolv1.Registration{{Key: "crawl", Spec: spec}})
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "PIGEON_RING", "PIGEON_ROOST", "PIGEON_SEED_KEY", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld after offering WebBackend = %q, want %q", got, want)
	}
	absent("command environment", tm.ChildEnv(listing, nil), []string{"CRAWLER_TOKEN", "CRAWLER_DEPTH"})

	// Unparseable manifest retains prior withheld vars until a valid manifest replaces it.
	installAt(t, cfg, "pigeon", "name: [pigeon\n")
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld during manifest parse error = %q, want %q", got, want)
	}
	absent("command environment", tm.ChildEnv(listing, nil), kept)
	installAt(t, cfg, "pigeon", "name: pigeon\nneeds: [PIGEON_TOKEN]\ngrants:\n  kinds: [chats]\n")
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld after manifest update = %q, want %q", got, want)
	}

	// Removing an extension releases all of its withheld variables.
	if err := os.RemoveAll(filepath.Join(Folder(cfg), "pigeon")); err != nil {
		t.Fatal(err)
	}
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("withheld after removing pigeon = %q, want %q", got, want)
	}
	holds("command environment", tm.ChildEnv(cfg, nil), map[string]string{"PIGEON_TOKEN": "value of PIGEON_TOKEN",
		"PIGEON_ROOST": "value of PIGEON_ROOST", "PIGEON_RING": "value of PIGEON_RING", "PIGEON_SEED_KEY": "value of PIGEON_SEED_KEY"})
}
