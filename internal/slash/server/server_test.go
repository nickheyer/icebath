package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
)

type stubRegistrant []slash.Command

func (s stubRegistrant) Commands(*config.Config) []slash.Command { return s }

// answer returns a Run that answers with text.
func answer(text string) func(context.Context, *slash.Call) (string, error) {
	return func(context.Context, *slash.Call) (string, error) { return text, nil }
}

// settings returns the settings of a new settings folder with the default profile in use. before, when not nil, is given the settings
// before they are loaded, which is when a server over them is made.
func settings(t *testing.T, before func(cfg *config.Config)) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if before != nil {
		before(cfg)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// hosted returns the settings of a new settings folder and a server over them that is not listening, which a client in this process
// reaches through its services.
func hosted(t *testing.T) (*config.Config, *server.Server) {
	t.Helper()
	var srv *server.Server
	cfg := settings(t, func(cfg *config.Config) { srv = server.New(cfg) })
	t.Cleanup(func() { srv.Close() })
	return cfg, srv
}

func newTestService(t *testing.T, commands ...slash.Command) (*service, *config.Config) {
	t.Helper()
	cfg := settings(t, nil)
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
		slash.Command{Name: "undo", Usage: "[n]", Help: "Undo the last turn", Run: answer("Undone.")},
		slash.Command{Name: "settings", Help: "Open settings", LocalOnly: true, Sessionless: true, ReadOnly: true,
			UiAction: slash.OpenView("settings"), Run: answer("Settings.")},
		slash.Command{Name: "sandbox", Help: "Choose where commands run", Sessionless: true,
			UiAction: slash.OpenView("sandbox").WithArgument("status"), Run: answer("Local.")},
		slash.Command{Name: "steer", Usage: "<message>", Help: "Steer the agent", Run: answer("Steered.")},
		slash.Command{Name: "browse", Help: "Open the docs in the client's browser", LocalOnly: true, Sessionless: true,
			Needs:    []string{slash.ActionFeature(slash.ActionOpen)},
			UiAction: slash.ClientAction(slash.ActionOpen).WithArgument("https://example.test/docs"),
			Run:      answer("The docs are at https://example.test/docs.")},
		// A command with no Run of its own only asks a client to act, which makes it the client's own, so the server lists it to nobody.
		slash.Command{Name: "copy", Help: "Copy the last answer", UiAction: slash.ClientAction(slash.ActionOpen)},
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
	if len(whole) != 5 || whole["copy"] != nil {
		t.Fatalf("List with no surface returned %d commands, want the whole catalog of 5 without the client's own /copy", len(whole))
	}
	undo := whole["undo"]
	if !undo.GetNeedsSession() || undo.GetLocalOnly() || undo.GetUiAction() != nil || len(undo.GetNeeds()) != 0 || undo.GetReadOnly() ||
		undo.GetArgumentRequired() {
		t.Errorf("undo = %+v, want a session command that takes an optional argument with nothing else set", undo)
	}
	if got := undo.GetWho().GetCallers(); !slices.Equal(got, []slashv1.CallerKind{slashv1.CallerKind_CALLER_KIND_HERE,
		slashv1.CallerKind_CALLER_KIND_AWAY, slashv1.CallerKind_CALLER_KIND_CHAT}) {
		t.Errorf("undo is for %v, want every caller but an agent", got)
	}
	if !whole["steer"].GetArgumentRequired() {
		t.Error("steer, whose usage needs a message, does not say it needs an argument")
	}
	view := whole["settings"]
	if view.GetNeedsSession() || !view.GetLocalOnly() || !view.GetReadOnly() {
		t.Errorf("settings = (NeedsSession:%v LocalOnly:%v ReadOnly:%v), want (false, true, true)", view.GetNeedsSession(),
			view.GetLocalOnly(), view.GetReadOnly())
	}
	if got := view.GetWho().GetCallers(); !slices.Equal(got, []slashv1.CallerKind{slashv1.CallerKind_CALLER_KIND_HERE,
		slashv1.CallerKind_CALLER_KIND_AWAY}) {
		t.Errorf("settings is for %v, want icebath's clients", got)
	}
	if got := view.GetUiAction(); got.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW || got.GetTarget() != "settings" {
		t.Errorf("settings UiAction = %+v, want OPEN_VIEW settings", got)
	}
	if got := whole["sandbox"].GetUiAction(); got.GetTarget() != "sandbox" || got.GetArgument() != "status" {
		t.Errorf("sandbox UiAction = %+v, want target sandbox with argument status", got)
	}
	// The catalog says what a client has to declare to be offered a command whose answer asks it to act.
	browse := whole["browse"]
	if got := browse.GetUiAction(); got.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION || got.GetTarget() != slash.ActionOpen {
		t.Errorf("browse UiAction = %+v, want CLIENT_ACTION open", got)
	}
	if got := browse.GetNeeds(); len(got) != 1 || got[0] != "action.open" {
		t.Errorf("browse Needs = %v, want [action.open]", got)
	}

	// A client that declared nothing is offered every command but the one that needs a client action, under each name of its surface.
	for _, surface := range []string{"tui", "web", "webapp", "desktop", "gui", "mobile", "local", "cli", "oneshot"} {
		got := list(surface)
		if got["undo"] == nil || got["settings"] == nil || got["sandbox"] == nil {
			t.Errorf("List(surface=%q) = %v, want undo, settings and sandbox", surface, got)
		}
		if got["browse"] != nil || got["copy"] != nil {
			t.Errorf("List(surface=%q) offers /browse to a client that did not declare action.open, or the client's own /copy", surface)
		}
	}
	// A chat app is offered no local command.
	for _, surface := range []string{"telegram", "discord", "slack"} {
		got := list(surface)
		if got["undo"] == nil || got["sandbox"] == nil {
			t.Errorf("List(surface=%q) = %v, want undo and sandbox", surface, got)
		}
		if got["settings"] != nil || got["browse"] != nil {
			t.Errorf("List(surface=%q) offers a local command to a chat app", surface)
		}
	}
}

// TestCompleteAndSuggestFollowList verifies that completion and suggestion leave out what List leaves out.
func TestCompleteAndSuggestFollowList(t *testing.T) {
	svc, _ := newTestService(t,
		slash.Command{Name: "settings", Help: "Open settings", LocalOnly: true, Sessionless: true, UiAction: slash.OpenView("settings"),
			Run: answer("Settings.")},
		slash.Command{Name: "status", Help: "Show status", Run: answer("Fine.")},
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

// keeper is a command that keeps itself to icebath's clients, one verb to the server's computer and one to a connection that reaches
// every profile.
func keeper() slash.Command {
	return slash.Command{Name: "keeper", Usage: "[list|reset|serve]", Help: "Keep things", Run: answer("Kept."),
		Who: []slash.Who{
			{Callers: slash.Clients, Because: "changes this profile"},
			{Verbs: []string{"reset"}, Callers: slash.Here, Because: "erases notes for good"},
			{Verbs: []string{"serve"}, Host: true, Because: "acts on the whole server"},
		}}
}

// words returns the verbs a listed command gives.
func words(command *slashv1.Command) []string {
	var out []string
	for _, verb := range command.GetVerbs() {
		out = append(out, verb.GetWord())
	}
	return out
}

// TestListGivesEachConnectionItsVerbs verifies that List reads the connection of the request: a client in the server's own process is
// on the server's computer and is listed every verb, and a request with no ticket and no in-process connection is a client away that is
// not listed the verb kept to the server's computer. Completion follows the same connection.
func TestListGivesEachConnectionItsVerbs(t *testing.T) {
	cfg, srv := hosted(t)
	host := slash.New()
	host.Register(stubRegistrant{keeper()})
	Register(srv, cfg, host)
	svc := &service{config: cfg, slash: host, host: srv}

	conn := slashv1connect.NewSlashServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	listed, err := conn.List(t.Context(), &slashv1.ListRequest{Profile: "default", Surface: "tui"})
	if err != nil {
		t.Fatalf("List in the server's process: %v", err)
	}
	inProcess := indexByName(listed.GetCommands())["keeper"]
	if got := words(inProcess); !slices.Equal(got, []string{"list", "reset", "serve"}) {
		t.Errorf("verbs in the server's process = %v, want every verb", got)
	}
	reset := inProcess.GetVerbs()[1]
	if got := reset.GetWho().GetCallers(); !slices.Equal(got, []slashv1.CallerKind{slashv1.CallerKind_CALLER_KIND_HERE}) {
		t.Errorf("the reset verb is for %v, want the server's computer alone", got)
	}
	if serve := inProcess.GetVerbs()[2]; !serve.GetWho().GetHost() {
		t.Errorf("the serve verb = %+v, want it kept to a connection that reaches every profile", serve)
	}
	if completed, err := conn.Complete(t.Context(), &slashv1.CompleteRequest{Profile: "default", Surface: "tui",
		Line: "/keeper re"}); err != nil || len(completed.GetOffers()) != 1 || completed.GetOffers()[0].GetShown() != "reset" {
		t.Errorf("Complete(/keeper re) in the server's process = %v, %v, want reset", completed.GetOffers(), err)
	}

	away, err := svc.List(t.Context(), &slashv1.ListRequest{Profile: "default", Surface: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if got := words(indexByName(away.GetCommands())["keeper"]); !slices.Equal(got, []string{"list", "serve"}) {
		t.Errorf("verbs for a client away = %v, want reset left out", got)
	}
	if completed, err := svc.Complete(t.Context(), &slashv1.CompleteRequest{Profile: "default", Surface: "web",
		Line: "/keeper res"}); err != nil || slices.ContainsFunc(completed.GetOffers(), func(offer *slashv1.Offer) bool {
		return offer.GetShown() == "reset"
	}) {
		t.Errorf("Complete(/keeper res) away = %v, %v, want reset left out", completed.GetOffers(), err)
	}

	chat, err := svc.List(t.Context(), &slashv1.ListRequest{Profile: "default", Surface: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	if indexByName(chat.GetCommands())["keeper"] != nil {
		t.Error("a chat app is listed a command kept to icebath's clients")
	}
}

// TestAProfileTicketIsListedNoVerbOfTheWholeServer verifies that a client this computer's control channel minted a ticket for one
// profile is on the server's computer, so it is listed the verb kept to that computer, and is not listed the verb that acts on the whole
// server.
func TestAProfileTicketIsListedNoVerbOfTheWholeServer(t *testing.T) {
	var ticketed func(profile, purpose, scope string, check func(ctx context.Context))
	cfg := settings(t, func(cfg *config.Config) { ticketed = servertest.Ticketed(t, cfg) })
	host := slash.New()
	host.Register(stubRegistrant{keeper()})
	svc := &service{config: cfg, slash: host}
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		scoped, err := svc.List(ctx, &slashv1.ListRequest{Profile: "default", Surface: "web"})
		if err != nil {
			t.Fatal(err)
		}
		if got := words(indexByName(scoped.GetCommands())["keeper"]); !slices.Equal(got, []string{"list", "reset"}) {
			t.Errorf("verbs for a profile ticket = %v, want list and reset", got)
		}
	})
}

// TestAClientActionIsListedToAClientThatPerformsIt verifies that the server offers the feature of every client action, and lists a
// command's client action to a window that declared it performs it and to no other window.
func TestAClientActionIsListedToAClientThatPerformsIt(t *testing.T) {
	cfg, srv := hosted(t)
	host := slash.New()
	host.Register(stubRegistrant{{Name: "docs", Help: "Read the docs", Run: answer("The docs are at https://example.test/docs."),
		UiAction: slash.ClientAction(slash.ActionOpen).WithArgument("https://example.test/docs")}})
	Register(srv, cfg, host)
	serverserver.Register(srv)
	if got := (&service{}).Offers().Features; !slices.Equal(got, []string{"action.open"}) {
		t.Errorf("Offers().Features = %v, want [action.open]", got)
	}
	window := func(features ...string) slashv1connect.SlashServiceClient {
		t.Helper()
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		if _, err := client.Hello(t.Context(), conn, client.Info{Name: "acme", Kind: "webapp", Answers: true, ClientFeatures: features},
			nil); err != nil {
			t.Fatalf("Hello with %v: %v", features, err)
		}
		return slashv1connect.NewSlashServiceClient(conn)
	}
	for _, tc := range []struct {
		name     string
		features []string
		told     bool
	}{
		{"a window that opens links", []string{"action.open"}, true},
		{"a window that does not", nil, false},
	} {
		listed, err := window(tc.features...).List(t.Context(), &slashv1.ListRequest{Profile: "default", Surface: "web"})
		if err != nil {
			t.Fatalf("%s: List: %v", tc.name, err)
		}
		docs := indexByName(listed.GetCommands())["docs"]
		if docs == nil {
			t.Fatalf("%s: /docs is not listed", tc.name)
		}
		if got := docs.GetUiAction() != nil; got != tc.told {
			t.Errorf("%s: told of the open action = %v, want %v", tc.name, got, tc.told)
		}
	}
}
