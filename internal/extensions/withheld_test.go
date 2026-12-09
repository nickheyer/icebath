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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A registrant of the terminal of the test's own that hands the profile's commands a variable, as Raft hands them the profile its program
// runs as
type handing struct{}

func (handing) Backends() []terminal.Backend { return nil }

func (handing) Supplies(*config.Config) map[string]string {
	return map[string]string{"SAMPLE_HANDED": "handed"}
}

// Writes the manifest of an extension into the profile's extensions folder, as an install leaves it there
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

// What an extension declares as its own no command gets once the extension brings a kind whose variables are icebath's alone: a kind of
// trust its manifest grants, whether it is on or not, or another kind its code offered to register. A variable it marks as kept is kept
// whatever it brings, and one it marks as open is not. The variables icebath declares itself stay as they are, the extension still reads
// its own through the host, and one removed keeps nothing
func TestCommandsGoWithoutWhatExtensionsKeep(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	tm.Register(handing{})
	h := New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	// A kind of trust and one every extension may bring whose variables are icebath's alone, as a chat app's and a web backend's are, and one
	// whose variables stay the user's, as a tool's do
	h.Register(Parts{Take: []Kind{{Noun: "chat app", Spec: &protocolv1.ChatApp{}, Grant: "chats", Private: true},
		{Noun: "web backend", Spec: &protocolv1.WebBackend{}, Private: true}, {Noun: "tool", Spec: &protocolv1.Tool{}}}})
	// A setting of icebath's own that leaves its variable to commands, as the one of Google Cloud's project does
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

	// A chat app's extension, a web backend's that grants nothing, and a tool's that keeps one variable of its own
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
	// Kept from commands: the chat app's own variables, its secret setting's whatever it says, and the one the tool's extension keeps.
	// Left to them: what the chat app's extension leaves open, what icebath declares itself, and what extensions of no private kind declare
	kept := []string{"PIGEON_TOKEN", "PIGEON_ROOST", "PIGEON_RING", "PIGEON_SEED_KEY", "TOOLBOX_SERVICE_URL"}
	open := map[string]string{"PIGEON_CLI_HOME": "value of PIGEON_CLI_HOME", "PIGEON_LOFT": "value of PIGEON_LOFT",
		"SAMPLE_SHARED_PROJECT": "value of SAMPLE_SHARED_PROJECT", "SAMPLE_HANDED": "handed", "TOOLBOX_TOKEN": "value of TOOLBOX_TOKEN",
		"CRAWLER_TOKEN": "value of CRAWLER_TOKEN", "CRAWLER_DEPTH": "value of CRAWLER_DEPTH"}
	for _, name := range slices.Concat(kept, slices.Collect(maps.Keys(open))) {
		t.Setenv(name, "value of "+name)
	}
	// The passthrough list is the one of the profile's settings alone, and one that names every variable of the extensions
	_, passthrough, _ := cfg.Setting(terminalconfig.EnvPassthrough)
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	listing := cfg.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: slices.Concat(kept, slices.Collect(maps.Keys(open)))}})

	// The variables the extensions keep, the chat app's whether it is off or on, its secret setting's among them whatever that says
	want := []string{"PIGEON_RING", "PIGEON_ROOST", "PIGEON_SEED_KEY", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands while they are off, want %q", got, want)
	}
	if err := h.Turn(cfg, "pigeon", true); err != nil {
		t.Fatal(err)
	}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands while the chat app's is on, want %q", got, want)
	}
	absent := func(where string, got map[string]string, names []string) {
		t.Helper()
		for _, name := range names {
			if value, ok := got[name]; ok {
				t.Errorf("%s has %s=%q, which an extension keeps from every command", where, name, value)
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
	absent("a command's environment", tm.ChildEnv(cfg, nil), kept)
	holds("a command's environment", tm.ChildEnv(cfg, nil), open)
	passed := tm.Passthrough(listing)
	for _, name := range kept {
		if passed[name] {
			t.Errorf("the passthrough list gives %s, which an extension keeps from every command", name)
		}
	}
	for name := range open {
		if !passed[name] {
			t.Errorf("the passthrough list leaves out %s, which no extension keeps", name)
		}
	}
	absent("a command's environment with the list", tm.ChildEnv(listing, nil), kept)
	holds("a command's environment with the list", tm.ChildEnv(listing, nil), open)
	absent("what a sandbox is forwarded", tm.Forwarded(listing), kept)
	holds("what a sandbox is forwarded", tm.Forwarded(listing), open)

	// The chat app's program goes without what it keeps, with what the host sets for it, and reads what it keeps through the host
	pigeon, ok := h.Extension(cfg, "pigeon")
	if !ok {
		t.Fatal("the chat app's extension is not installed")
	}
	guest := h.guest(cfg.Profile(), pigeon)
	data := filepath.Join(dir, "pigeon-data")
	environ := guest.environ(cfg, data)
	if !slices.Contains(environ, dataVariable+"="+data) || !slices.Contains(environ, nameVariable+"=pigeon") {
		t.Errorf("the chat app's program has the environment %q, without what the host sets for it", environ)
	}
	if slices.ContainsFunc(environ, func(line string) bool { return strings.HasPrefix(line, "PIGEON_TOKEN=") }) {
		t.Error("the chat app's program has PIGEON_TOKEN in its environment, which its extension keeps from every command")
	}
	asked := &protocolv1.Frame{Body: &protocolv1.Frame_GetEnv{GetEnv: &protocolv1.GetEnv{Name: "PIGEON_TOKEN"}}}
	answer, err := guest.serve(context.Background(), asked)
	variable, isVariable := answer.(*protocolv1.Variable)
	if err != nil || !isVariable || !variable.GetSet() || variable.GetValue() != "value of PIGEON_TOKEN" {
		t.Errorf("the chat app's extension asked for PIGEON_TOKEN and was answered %v, %v", answer, err)
	}

	// The web backend's extension keeps its variables once its code offered a web backend, as the code of an extension that runs does
	crawler, ok := h.Extension(cfg, "crawler")
	if !ok {
		t.Fatal("the web backend's extension is not installed")
	}
	spec, err := anypb.New(&protocolv1.WebBackend{})
	if err != nil {
		t.Fatal(err)
	}
	h.offer(crawler, []*protocolv1.Registration{{Key: "crawl", Spec: spec}})
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "PIGEON_RING", "PIGEON_ROOST", "PIGEON_SEED_KEY", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands once the web backend's offered one, want %q", got, want)
	}
	absent("a command's environment", tm.ChildEnv(listing, nil), []string{"CRAWLER_TOKEN", "CRAWLER_DEPTH"})

	// An extension whose manifest can't be read keeps what it kept while it could, its secret setting's among it, and a manifest that reads
	// again decides afresh
	installAt(t, cfg, "pigeon", "name: [pigeon\n")
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands while the chat app's manifest can't be read, want %q", got, want)
	}
	absent("a command's environment", tm.ChildEnv(listing, nil), kept)
	installAt(t, cfg, "pigeon", "name: pigeon\nneeds: [PIGEON_TOKEN]\ngrants:\n  kinds: [chats]\n")
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "PIGEON_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands once the chat app's manifest declares less, want %q", got, want)
	}

	// A removed extension keeps nothing
	if err := os.RemoveAll(filepath.Join(Folder(cfg), "pigeon")); err != nil {
		t.Fatal(err)
	}
	want = []string{"CRAWLER_DEPTH", "CRAWLER_TOKEN", "TOOLBOX_SERVICE_URL"}
	if got := tm.Withholds(cfg); !slices.Equal(got, want) {
		t.Errorf("the extensions keep %q from commands once the chat app's is removed, want %q", got, want)
	}
	holds("a command's environment", tm.ChildEnv(cfg, nil), map[string]string{"PIGEON_TOKEN": "value of PIGEON_TOKEN",
		"PIGEON_ROOST": "value of PIGEON_ROOST", "PIGEON_RING": "value of PIGEON_RING", "PIGEON_SEED_KEY": "value of PIGEON_SEED_KEY"})
}
