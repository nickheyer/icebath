package slash

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// building is a prompt builder that answers every preview with one section and one tool, and remembers the surface of each preview.
type building struct {
	mu    sync.Mutex
	asked []string
}

func (b *building) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	return []prompt.Section{{Tier: prompt.Stable, Name: "advice", Text: "Advice for " + env.Platform + "."}}, nil
}

func (b *building) Refresh(context.Context, *config.Config, string) error { return nil }

func (b *building) Preview(_ context.Context, cfg *config.Config, directory, platform string) (*prompt.Env, map[string]string, error) {
	b.mu.Lock()
	b.asked = append(b.asked, platform)
	b.mu.Unlock()
	definitions := []map[string]any{{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{}}}}
	return &prompt.Env{Config: cfg, Cwd: directory, Platform: platform, Model: "model-a", Definitions: definitions},
		map[string]string{"read": "files"}, nil
}

// last returns the surface of the latest preview, or "" when none was built.
func (b *building) last() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.asked) == 0 {
		return ""
	}
	return b.asked[len(b.asked)-1]
}

// sizing returns /size over a prompt host with the builder registered, and the settings its calls run with.
func sizing(t *testing.T) (commands, *building, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	p := prompt.New()
	builder := &building{}
	p.Register(builder)
	return commands{prompt: p}, builder, cfg
}

// TestSizeIsBuiltForTheCallersSurface verifies that /size with no argument measures the prompt for the surface the caller is on: a
// client of no stated kind, the client kind its window declared, or the chat app it writes from, and that the answer names the
// surface, the model, the parts, the tiers and the tools.
func TestSizeIsBuiltForTheCallersSurface(t *testing.T) {
	c, builder, cfg := sizing(t)
	for _, tc := range []struct {
		call *slash.Call
		want string
		says string
	}{
		{&slash.Call{}, surface.Local, "Surface: Other clients (local)"},
		{&slash.Call{Client: surface.Client{Kind: surface.Desktop}}, surface.Desktop, "Surface: Desktop apps (desktop)"},
		{&slash.Call{Platform: "Telegram"}, "telegram", "Surface: telegram"},
	} {
		tc.call.Config, tc.call.Cwd = cfg, t.TempDir()
		said, err := c.size(t.Context(), tc.call)
		if err != nil {
			t.Fatalf("/size from %+v: %v", tc.call.Caller(), err)
		}
		if builder.last() != tc.want {
			t.Errorf("/size from %+v was built for %q, want %q", tc.call.Caller(), builder.last(), tc.want)
		}
		for _, part := range []string{"A new session here starts with a prompt of", tc.says, "Model: model-a", "- advice:",
			"- Advice, which never changes:", "- Profile, time and setup, which changes per message:", "Tool descriptions:", "for 1 tool.",
			"- files: 1 tool,"} {
			if !strings.Contains(said, part) {
				t.Errorf("/size from %+v says %q, want it to contain %q", tc.call.Caller(), said, part)
			}
		}
		if tc.call.UiAction == nil {
			t.Errorf("/size from %+v asks the client to open no view", tc.call.Caller())
		}
	}
}

// TestSizeIsBuiltForANamedSurface verifies that /size measures the prompt for a surface prompt.Surfaces lists, named in any letter
// case or by another name of the same client kind.
func TestSizeIsBuiltForANamedSurface(t *testing.T) {
	c, builder, cfg := sizing(t)
	for argument, want := range map[string]string{"TUI": surface.TUI, " cron ": surface.Cron, "web": surface.Webapp, "api_server": surface.APIServer} {
		said, err := c.size(t.Context(), &slash.Call{Config: cfg, Argument: argument, Platform: "telegram"})
		if err != nil {
			t.Fatalf("/size %s: %v", argument, err)
		}
		if builder.last() != want || !strings.Contains(said, "("+want+")") {
			t.Errorf("/size %s was built for %q and says %q, want %q", argument, builder.last(), said, want)
		}
	}
}

// TestSizeRefusesWhatItCannotMeasure verifies that /size refuses an unknown surface and a profile named from a chat app with whole
// sentences and builds nothing, answers help with the surfaces it takes, and says why when no prompt builder is registered.
func TestSizeRefusesWhatItCannotMeasure(t *testing.T) {
	c, builder, cfg := sizing(t)
	said, err := c.size(t.Context(), &slash.Call{Config: cfg, Argument: "pigeon"})
	if err != nil || !strings.HasPrefix(said, "⚠ /size usage: "+usage) ||
		!strings.Contains(said, "pigeon is not a surface a prompt is built for. Name one of local, desktop,") ||
		!strings.HasSuffix(said, "or none for the surface you are on.") {
		t.Errorf("/size pigeon = %q, %v, want the usage and a sentence naming the surfaces", said, err)
	}
	said, err = c.size(t.Context(), &slash.Call{Config: cfg, Argument: "@default", Platform: "telegram"})
	if err != nil || !strings.Contains(said, "A chat app is answered about the profile it runs on, so name no profile there.") {
		t.Errorf("/size @default from a chat app = %q, %v, want a refusal", said, err)
	}
	if builder.last() != "" {
		t.Errorf("a refused /size built a prompt for %q", builder.last())
	}
	if said, err := c.size(t.Context(), &slash.Call{Config: cfg, Argument: "help"}); err != nil || !strings.Contains(said, "Usage: /size ") ||
		!strings.Contains(said, "tui (Terminal clients)") {
		t.Errorf("/size help = %q, %v, want the usage and the surfaces", said, err)
	}
	empty := commands{prompt: prompt.New()}
	if _, err := empty.size(t.Context(), &slash.Call{Config: cfg}); err == nil ||
		!strings.HasPrefix(err.Error(), "The prompt could not be built. No prompt builder is registered.") {
		t.Errorf("/size with no prompt builder = %v, want a sentence that says so", err)
	}
}
