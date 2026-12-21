package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
)

type stubRegistrant []slash.Command

func (s stubRegistrant) Commands(*config.Config) []slash.Command { return s }

func newTestService(t *testing.T, commands ...slash.Command) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host := slash.New()
	host.Register(stubRegistrant(commands))
	return &service{config: cfg, slash: host}, cfg
}

func indexByName(commands []*slashv1.Command) map[string]*slashv1.Command {
	out := make(map[string]*slashv1.Command, len(commands))
	for _, cmd := range commands {
		out[cmd.GetName()] = cmd
	}
	return out
}

// TestListGivesEachCallerItsCommands verifies that List serializes what a client needs to know about a command, gives the whole
// catalog to a caller that names no surface, and gives a named surface the commands it is offered.
func TestListGivesEachCallerItsCommands(t *testing.T) {
	svc, _ := newTestService(t,
		slash.Command{Name: "undo", Help: "Undo the last turn"},
		slash.Command{Name: "settings", Help: "Open settings", LocalOnly: true, Sessionless: true, ReadOnly: true,
			UiAction: slash.OpenView("settings")},
		slash.Command{Name: "sandbox", Help: "Choose where commands run", Sessionless: true,
			UiAction: slash.OpenView("sandbox").WithArgument("status")},
		slash.Command{Name: "palette", Help: "Search all commands", LocalOnly: true, Sessionless: true,
			UiAction: slash.ClientAction("palette")},
	)
	list := func(surface string) map[string]*slashv1.Command {
		t.Helper()
		resp, err := svc.List(t.Context(), &slashv1.ListRequest{Profile: "default", Surface: surface})
		if err != nil {
			t.Fatalf("List(surface=%q) error: %v", surface, err)
		}
		return indexByName(resp.GetCommands())
	}

	whole := list("")
	if len(whole) != 4 {
		t.Fatalf("List with no surface returned %d commands, want the whole catalog of 4", len(whole))
	}
	if undo := whole["undo"]; !undo.GetNeedsSession() || undo.GetLocalOnly() || undo.GetUiAction() != nil || len(undo.GetNeeds()) != 0 {
		t.Errorf("undo = %+v, want a session command with nothing else set", undo)
	}
	settings := whole["settings"]
	if settings.GetNeedsSession() || !settings.GetLocalOnly() {
		t.Errorf("settings = (NeedsSession:%v LocalOnly:%v), want (false, true)", settings.GetNeedsSession(), settings.GetLocalOnly())
	}
	if got := settings.GetUiAction(); got.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW || got.GetTarget() != "settings" {
		t.Errorf("settings UiAction = %+v, want OPEN_VIEW settings", got)
	}
	if got := whole["sandbox"].GetUiAction(); got.GetTarget() != "sandbox" || got.GetArgument() != "status" {
		t.Errorf("sandbox UiAction = %+v, want target sandbox with argument status", got)
	}
	// The catalog says what a client has to declare to be offered a client action.
	palette := whole["palette"]
	if got := palette.GetUiAction(); got.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION || got.GetTarget() != "palette" {
		t.Errorf("palette UiAction = %+v, want CLIENT_ACTION palette", got)
	}
	if got := palette.GetNeeds(); len(got) != 1 || got[0] != "action.palette" {
		t.Errorf("palette Needs = %v, want [action.palette]", got)
	}

	// A client that declared nothing is offered every command but the client action, under each name of its surface.
	for _, surface := range []string{"tui", "web", "webapp", "desktop", "gui", "mobile", "local", "cli", "oneshot"} {
		got := list(surface)
		if got["undo"] == nil || got["settings"] == nil || got["sandbox"] == nil {
			t.Errorf("List(surface=%q) = %v, want undo, settings and sandbox", surface, got)
		}
		if got["palette"] != nil {
			t.Errorf("List(surface=%q) offers the palette to a client that did not declare it", surface)
		}
	}
	// A chat app is offered no local command.
	for _, surface := range []string{"telegram", "discord", "slack"} {
		got := list(surface)
		if got["undo"] == nil || got["sandbox"] == nil {
			t.Errorf("List(surface=%q) = %v, want undo and sandbox", surface, got)
		}
		if got["settings"] != nil || got["palette"] != nil {
			t.Errorf("List(surface=%q) offers a local command to a chat app", surface)
		}
	}
}

// TestCompleteAndSuggestFollowList verifies that completion and suggestion leave out what List leaves out.
func TestCompleteAndSuggestFollowList(t *testing.T) {
	svc, _ := newTestService(t,
		slash.Command{Name: "settings", Help: "Open settings", LocalOnly: true, Sessionless: true, UiAction: slash.OpenView("settings")},
		slash.Command{Name: "status", Help: "Show status"},
	)
	complete := func(surface, line string) []string {
		t.Helper()
		resp, err := svc.Complete(t.Context(), &slashv1.CompleteRequest{Profile: "default", Surface: surface, Line: line})
		if err != nil {
			t.Fatalf("Complete(%q, %q) error: %v", surface, line, err)
		}
		var shown []string
		for _, offer := range resp.GetOffers() {
			shown = append(shown, offer.GetShown())
		}
		return shown
	}
	if got := complete("web", "/se"); len(got) != 1 || got[0] != "/settings" {
		t.Errorf("Complete(web, /se) = %v, want [/settings]", got)
	}
	if got := complete("telegram", "/se"); len(got) != 0 {
		t.Errorf("Complete(telegram, /se) = %v, want none", got)
	}
	if got := complete("telegram", "/st"); len(got) != 1 || got[0] != "/status" {
		t.Errorf("Complete(telegram, /st) = %v, want [/status]", got)
	}
	suggest := func(surface, line string) string {
		t.Helper()
		resp, err := svc.Suggest(t.Context(), &slashv1.SuggestRequest{Profile: "default", Surface: surface, Line: line})
		if err != nil {
			t.Fatalf("Suggest(%q, %q) error: %v", surface, line, err)
		}
		return resp.GetSuffix()
	}
	if got := suggest("web", "/se"); got != "ttings" {
		t.Errorf("Suggest(web, /se) = %q, want ttings", got)
	}
	if got := suggest("telegram", "/se"); got != "" {
		t.Errorf("Suggest(telegram, /se) = %q, want nothing", got)
	}
}
