package gateway

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/tips"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// TestTheResetNoticeEndsWithATipTheChatCanActOn verifies that the notice of a session someone started with a reset word ends with one
// labeled tip about a command that chat app is offered, in the chat's language, and with nothing once the profile turns command tips
// off or no tip fits.
func TestTheResetNoticeEndsWithATipTheChatCanActOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gatewayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	commands := &slash.Registry{}
	// Each answers with nothing, since the registry leaves out a command with no Run of its own.
	answer := func(context.Context, *slash.Call) (string, error) { return "", nil }
	commands.Register(slash.Commands{{Name: "background", Run: answer}, {Name: "rollback", LocalOnly: true, Run: answer}})
	g := &Gateway{commands: commands}

	var background tips.Tip
	for _, tip := range tips.All() {
		if slices.Equal(tip.Commands, []string{"background"}) {
			background = tip
		}
	}
	if background.Key == "" {
		t.Fatal("the catalog has no tip about /background")
	}
	for range 10 {
		if got, want := g.resetTip(t.Context(), cfg, "telegram"), "\n\n💡 Tip: "+background.Text; got != want {
			t.Fatalf("resetTip(telegram) = %q, want %q, the one tip about a command the chat is offered", got, want)
		}
	}

	german := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		background.Key: {Text: "Hintergrundtipp"},
		"Tip: %s":      {Text: "Tipp: %s"},
	})
	if got := g.resetTip(lang.With(t.Context(), german), cfg, "telegram"); got != "\n\n💡 Tipp: Hintergrundtipp" {
		t.Errorf("resetTip in German = %q, want the tip and its label translated", got)
	}

	if got := (&Gateway{commands: &slash.Registry{}}).resetTip(t.Context(), cfg, "telegram"); got != "" {
		t.Errorf("resetTip with no tip that fits = %q, want nothing", got)
	}
	if err := cfg.Change(gatewayconfig.Tips, false); err != nil {
		t.Fatal(err)
	}
	if got := g.resetTip(t.Context(), cfg, "telegram"); got != "" {
		t.Errorf("resetTip with command tips off = %q, want nothing", got)
	}
}
