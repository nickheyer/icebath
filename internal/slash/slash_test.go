package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

type stubRegistrant []Command

func (s stubRegistrant) Commands(*config.Config) []Command { return s }

// answer returns a Run that answers with text and asks the client for nothing itself.
func answer(text string) func(context.Context, *Call) (string, error) {
	return func(context.Context, *Call) (string, error) { return text, nil }
}

func testConfig(t *testing.T, registrants ...config.Registrant) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	for _, registrant := range registrants {
		cfg.Register(registrant)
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

// TestSplitAndCommandSupportWhitespaceBoundaries verifies that Split and Registry.Command split the leading command word on any
// whitespace rune, including newlines and tabs, without truncating multi-line arguments.
func TestSplitAndCommandSupportWhitespaceBoundaries(t *testing.T) {
	for _, c := range []struct {
		text, word, rest string
		spaced           bool
	}{
		{"/plan\nbuild a parser", "/plan", "build a parser", true},
		{"/plan\r\nbuild a parser", "/plan", "\nbuild a parser", true},
		{"/plan\tbuild a parser", "/plan", "build a parser", true},
		{"/plan build a parser", "/plan", "build a parser", true},
		{"/plan", "/plan", "", false},
	} {
		word, rest, spaced := Split(c.text)
		if word != c.word || rest != c.rest || spaced != c.spaced {
			t.Errorf("Split(%q) = (%q, %q, %v), want (%q, %q, %v)", c.text, word, rest, spaced, c.word, c.rest, c.spaced)
		}
	}

	cfg := testConfig(t)
	r := &Registry{}
	r.Register(stubRegistrant{{Name: "plan", Run: answer("Planned.")}})
	for _, c := range []struct {
		input, arg string
	}{
		{"/plan\nbuild a parser", "build a parser"},
		{"/plan\r\nbuild\ta parser", "build\ta parser"},
		{"  /plan\tbuild\nmore  ", "build\nmore"},
		{"/plan", ""},
	} {
		cmd, arg, ok := r.Command(cfg, c.input)
		if !ok || cmd.Name != "plan" || arg != c.arg {
			t.Errorf("Command(%q) = (%q, %q, %v), want (\"plan\", %q, true)", c.input, cmd.Name, arg, ok, c.arg)
		}
	}
}

// TestUiActionBuildersAndProto verifies the UiAction builders, that WithArgument copies, the protobuf form, and the client action
// vocabulary with the feature of each action.
func TestUiActionBuildersAndProto(t *testing.T) {
	cases := []struct {
		action   *UiAction
		wantKind slashv1.UiActionKind
		target   string
		arg      string
	}{
		{OpenView("sandbox").WithArgument("docker"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, "sandbox", "docker"},
		{OpenArea("general"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA, "general", ""},
		{OpenSetting("agent.reasoning_effort"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING, "agent.reasoning_effort", ""},
		{ClientAction(ActionOpen).WithArgument("https://example.test/signin"), slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, ActionOpen,
			"https://example.test/signin"},
		{OpenWidget("weather-ext", "forecast").WithArgument("Paris"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_WIDGET, "forecast", "Paris"},
	}
	for _, tc := range cases {
		proto := tc.action.Proto()
		if proto == nil {
			t.Fatalf("Proto(%+v) = nil, want non-nil", tc.action)
		}
		if proto.GetKind() != tc.wantKind || proto.GetTarget() != tc.target || proto.GetArgument() != tc.arg {
			t.Errorf("Proto = (%v, %q, %q), want (%v, %q, %q)", proto.GetKind(), proto.GetTarget(), proto.GetArgument(),
				tc.wantKind, tc.target, tc.arg)
		}
	}
	if got := OpenWidget("weather-ext", "forecast").Proto().GetExtension(); got != "weather-ext" {
		t.Errorf("OpenWidget Proto().Extension = %q, want weather-ext", got)
	}
	if got := (*UiAction)(nil).Proto(); got != nil {
		t.Errorf("nil UiAction.Proto() = %+v, want nil", got)
	}
	if got := (&UiAction{Target: "x"}).Proto(); got != nil {
		t.Errorf("UiAction with no kind Proto() = %+v, want nil", got)
	}
	base := OpenView("sandbox")
	if withArg := base.WithArgument("local"); base.Argument != "" || withArg.Argument != "local" {
		t.Fatalf("WithArgument changed its receiver: base %+v, copy %+v", base, withArg)
	}
	if got := ActionFeature(ActionOpen); got != "action.open" {
		t.Errorf("ActionFeature(open) = %q, want action.open", got)
	}
	if got := Actions(); !slices.Equal(got, []string{ActionOpen}) {
		t.Errorf("Actions() = %v, want only %s", got, ActionOpen)
	}
	if got := ActionFeatures(); !slices.Equal(got, []string{"action.open"}) {
		t.Errorf("ActionFeatures() = %v, want [action.open]", got)
	}

	// A caller is told of a client action only when it performs it, or when it names no client and is told about every command.
	opens := ClientAction(ActionOpen)
	for _, tc := range []struct {
		name   string
		caller Caller
		told   bool
	}{
		{"a client that opens links", Caller{Client: surface.Client{Surface: surface.Web, Features: []string{"action.open"}}}, true},
		{"a client that does not", Caller{Client: surface.Client{Surface: surface.Web}}, false},
		{"a caller that names no client", Caller{}, true},
	} {
		if got := opens.For(tc.caller) != nil; got != tc.told {
			t.Errorf("%s: told of the open action = %v, want %v", tc.name, got, tc.told)
		}
	}
	if got := OpenView("usage").For(Caller{Client: surface.Client{Surface: surface.Web}}); got == nil {
		t.Error("a view was withheld from a client, which every client is told of")
	}
}

// TestUiActionIsPartOfWhatACommandRuns verifies that a call asks the client for what the listing promised: a Run that asked for
// something itself wins, a bare call asks for the listed UiAction, and a client action only of a client that performs it. A command with
// no Run of its own only asks a client to act, which makes it the client's own: the registry neither lists nor runs it, and says so.
func TestUiActionIsPartOfWhatACommandRuns(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	r.Register(stubRegistrant{
		{
			Name:     "settings",
			UiAction: OpenView("settings"),
			Run: func(_ context.Context, call *Call) (string, error) {
				if call.Argument == "general" {
					call.Open(OpenArea("general"))
					return "General settings.", nil
				}
				return "Settings.", nil
			},
		},
		{Name: "docs", UiAction: ClientAction(ActionOpen).WithArgument("https://example.test/docs"),
			Run: answer("The docs are at https://example.test/docs.")},
		{Name: "copy", UiAction: ClientAction(ActionOpen)},
		{Name: "usage", UiAction: OpenView("usage")},
		View("goals", "[all]", "Standing goals", func(_ context.Context, call *Call) (string, error) { return "Goals: " + call.Argument, nil }),
	})
	opener := surface.Client{Surface: "web", Features: []string{"action.open"}}
	run := func(line string, client surface.Client) (string, *Call, Command) {
		t.Helper()
		cmd, arg, ok := r.Command(cfg, line)
		if !ok {
			t.Fatalf("Command(%s) unmatched", line)
		}
		call := &Call{Argument: arg, Config: cfg, Client: client}
		out, err := cmd.Run(t.Context(), call)
		if err != nil {
			t.Fatalf("%s Run error: %v", line, err)
		}
		return out, call, cmd
	}

	out, call, _ := run("/settings general", surface.Client{})
	if out != "General settings." || call.UiAction == nil || call.UiAction.Kind != UiActionOpenArea || call.UiAction.Target != "general" {
		t.Errorf("/settings general = %q with %+v, want its own OpenArea(general)", out, call.UiAction)
	}
	out, call, _ = run("/settings", surface.Client{})
	if out != "Settings." || call.UiAction == nil || call.UiAction.Kind != UiActionOpenView || call.UiAction.Target != "settings" {
		t.Errorf("bare /settings = %q with %+v, want the listed OpenView(settings)", out, call.UiAction)
	}
	out, call, _ = run("/settings other", surface.Client{})
	if out != "Settings." || call.UiAction != nil {
		t.Errorf("/settings other = %q with %+v, want text and no UiAction", out, call.UiAction)
	}

	// A command that runs on the server answers in full, and asks a client to act on the answer only when that client performs the
	// action.
	out, call, docs := run("/docs", opener)
	if out == "" || call.UiAction == nil || call.UiAction.Kind != UiActionClientAction || call.UiAction.Target != ActionOpen ||
		call.UiAction.Argument != "https://example.test/docs" {
		t.Errorf("/docs from a client that opens links = %q with %+v, want its text and the open action", out, call.UiAction)
	}
	if len(docs.Needs) != 0 {
		t.Errorf("/docs Needs = %v, want none: it answers every client", docs.Needs)
	}
	out, call, _ = run("/docs", surface.Client{Surface: "web"})
	if out == "" || call.UiAction != nil {
		t.Errorf("/docs from a client that does not open links = %q with %+v, want its text and no UiAction", out, call.UiAction)
	}

	// A view command opens its view on whatever it was given and answers with the facts the view shows.
	out, call, _ = run("/goals all", surface.Client{})
	if out != "Goals: all" || call.UiAction == nil || call.UiAction.Kind != UiActionOpenView || call.UiAction.Target != "goals" ||
		call.UiAction.Argument != "all" {
		t.Errorf("/goals all = %q with %+v, want its facts and OpenView(goals, all)", out, call.UiAction)
	}

	// A command with no Run of its own only asks a client to act, so the server neither lists nor runs it, and reports each.
	for _, name := range []string{"copy", "usage"} {
		if _, _, ok := r.Command(cfg, "/"+name); ok {
			t.Errorf("/%s, which only asks a client to act, was matched", name)
		}
		if slices.ContainsFunc(r.Commands(cfg), func(listed Command) bool { return listed.Name == name }) {
			t.Errorf("Commands() lists /%s, a command with no Run of its own", name)
		}
		if !slices.ContainsFunc(r.Dropped(cfg), func(drop Drop) bool { return drop.Command == name && drop.Holder == "" && drop.Defect() }) {
			t.Errorf("Dropped() does not report /%s as a command with no Run: %v", name, r.Dropped(cfg))
		}
	}
}

// TestOpenLinkAsksOnlyAClientThatOpensLinks verifies the open client action: it is asked of a client that declared it, with the link, and
// a link that works only on the server's computer is asked of no client the request does not show is there.
func TestOpenLinkAsksOnlyAClientThatOpensLinks(t *testing.T) {
	const link = "https://example.test/signin"
	opener := surface.Client{Surface: surface.Web, Features: []string{ActionFeature(ActionOpen)}}
	call := &Call{Client: opener}
	if !call.OpenLink(t.Context(), link, false) || call.UiAction == nil || call.UiAction.Kind != UiActionClientAction ||
		call.UiAction.Target != ActionOpen || call.UiAction.Argument != link {
		t.Errorf("OpenLink for a client that opens links asked %+v, want the open action on %s", call.UiAction, link)
	}
	call = &Call{Client: surface.Client{Surface: surface.Web}}
	if call.OpenLink(t.Context(), link, false) || call.UiAction != nil {
		t.Errorf("OpenLink asked %+v of a client that does not open links", call.UiAction)
	}
	call = &Call{Client: opener}
	if call.OpenLink(t.Context(), "  ", false) || call.UiAction != nil {
		t.Errorf("OpenLink asked %+v for no link", call.UiAction)
	}
	// A request with no connection of the server's computer behind it is no client there.
	call = &Call{Client: opener}
	if call.OpenLink(t.Context(), link, true) || call.UiAction != nil {
		t.Errorf("OpenLink asked a client the request does not show is on the server's computer to open %+v", call.UiAction)
	}
}

// TestRefusalIsTheOneRule verifies who is offered a command: by folder, by surface, and by declared client feature. A command that
// edits a setting is offered to every kind of client, since a setting is the server's and every client reaches it.
func TestRefusalIsTheOneRule(t *testing.T) {
	cfg := testConfig(t, config.Sections{{
		Key:   "slashtest",
		Title: "Slash test",
		About: "Settings the slash tests read",
		Settings: []config.Setting{
			{Key: "slashtest.chat_verbose", Title: "Chat verbose", About: "Turns the test command on in chats.", Default: false},
			{Key: "slashtest.depth", Title: "Depth", About: "A setting the test commands edit.", Default: "on"},
		},
	}})
	r := &Registry{}
	r.Register(stubRegistrant{
		{Name: "status", Help: "Show status", Run: answer("Fine.")},
		{Name: "browse", Help: "Open the docs in the client's browser", LocalOnly: true, Needs: []string{ActionFeature(ActionOpen)},
			UiAction: ClientAction(ActionOpen).WithArgument("https://example.test/docs"), Run: answer("The docs are at https://example.test/docs.")},
		{Name: "verbose", Help: "Adjust verbosity", ChatGate: "slashtest.chat_verbose", Run: answer("Verbose.")},
		{Name: "noshell", Help: "Off in shell sessions", Off: []string{"cli"}, Run: answer("Not here.")},
		{Name: "depth", Help: "Search depth", LocalOnly: true, UiAction: OpenSetting("slashtest.depth"), Run: answer("Depth is on.")},
		{Name: "usage", Help: "Token usage", LocalOnly: true, UiAction: OpenView("usage"), Run: answer("No tokens used.")},
	})
	offered := func(client surface.Client) []string {
		var out []string
		for _, c := range r.Offered(cfg, client, "") {
			out = append(out, c.Name)
		}
		return out
	}
	declared := surface.Client{Surface: "tui", Kind: "tui", Features: []string{"action.open"}}
	cases := []struct {
		name   string
		client surface.Client
		want   []string
	}{
		{"whole catalog for no surface", surface.Client{}, []string{"status", "browse", "verbose", "noshell", "depth", "usage"}},
		{"terminal client that declared open", declared, []string{"status", "browse", "verbose", "noshell", "depth", "usage"}},
		{"terminal client by surface alone has no client action", surface.Client{Surface: "TUI"}, []string{"status", "verbose", "noshell",
			"depth", "usage"}},
		{"web client that declared open", surface.Client{Surface: "web", Features: []string{"action.open"}},
			[]string{"status", "browse", "verbose", "noshell", "depth", "usage"}},
		{"any kind is offered a setting's command", surface.Client{Surface: "tui", Kind: "webapp"}, []string{"status", "verbose", "noshell",
			"depth", "usage"}},
		{"oneshot is a shell session", surface.Client{Surface: "oneshot"}, []string{"status", "verbose", "depth", "usage"}},
		{"chat app", surface.Client{Surface: "telegram"}, []string{"status", "noshell"}},
		// A code editor is no icebath client, and has no chat for a chat-gated command to act on.
		{"code editor", surface.Client{Surface: surface.ACP}, []string{"status", "noshell"}},
	}
	for _, tc := range cases {
		if got := offered(tc.client); !slices.Equal(got, tc.want) {
			t.Errorf("%s: offered = %v, want %v", tc.name, got, tc.want)
		}
	}

	byName := map[string]Command{}
	for _, c := range r.Commands(cfg) {
		byName[c.Name] = c
	}
	if got := byName["depth"].Refusal(cfg, surface.Client{Surface: "web"}, ""); got != "" {
		t.Errorf("depth refusal for web = %q, want it offered", got)
	}
	if got := byName["browse"].Refusal(cfg, surface.Client{Surface: "web"}, ""); got != "/browse needs a client that offers action.open, and this client does not." {
		t.Errorf("browse refusal for a client that did not declare action.open = %q", got)
	}
	if got := byName["browse"].Refusal(cfg, surface.Client{Surface: "telegram"}, ""); got != "/browse is not available here. It works in an icebath client." {
		t.Errorf("browse refusal for a chat app = %q, want the local command refusal", got)
	}

	// Completion and suggestion follow the same rule.
	if offers := r.Complete(t.Context(), cfg, "/bro", Where{Platform: "telegram"}).Offers; len(offers) != 0 {
		t.Errorf("Complete(/bro, telegram) = %+v, want empty", offers)
	}
	if offers := r.Complete(t.Context(), cfg, "/bro", Where{Client: declared}).Offers; len(offers) != 1 || offers[0].Shown != "/browse" {
		t.Errorf("Complete(/bro, declared) = %+v, want [/browse]", offers)
	}
	if offers := r.Complete(t.Context(), cfg, "/bro", Where{Platform: "web"}).Offers; len(offers) != 0 {
		t.Errorf("Complete(/bro, undeclared web) = %+v, want empty", offers)
	}
	if got := r.Suggest(t.Context(), cfg, "/bro", Where{Client: declared}); got.Suffix != "wse" {
		t.Errorf("Suggest(/bro, declared) = %+v, want suffix wse", got)
	}
	if got := r.Suggest(t.Context(), cfg, "/bro", Where{Platform: "web"}); got.Suffix != "" {
		t.Errorf("Suggest(/bro, undeclared web) = %+v, want empty", got)
	}
	if got := r.Suggest(t.Context(), cfg, "/dep", Where{Platform: "web"}); got.Suffix != "th" {
		t.Errorf("Suggest(/dep, web) = %+v, want suffix th", got)
	}

	// Turning the chat setting on offers the gated command to a chat app, and a local command stays out.
	if err := cfg.Set("slashtest.chat_verbose", true); err != nil {
		t.Fatal(err)
	}
	if got := offered(surface.Client{Surface: "telegram"}); !slices.Equal(got, []string{"status", "verbose", "noshell"}) {
		t.Errorf("chat app after the gate is on = %v, want status, verbose and noshell", got)
	}
	// The gate opens chat apps alone: a surface with no chat thread is still not offered what could only fail there.
	for _, place := range []string{surface.ACP, surface.Webhook, surface.Subagent} {
		if got := offered(surface.Client{Surface: place}); !slices.Equal(got, []string{"status", "noshell"}) {
			t.Errorf("%s after the gate is on = %v, want status and noshell", place, got)
		}
	}
	if got := byName["verbose"].Refusal(cfg, surface.Client{Surface: surface.ACP}, ""); got != "/verbose works in an icebath client and in chat apps." {
		t.Errorf("verbose refusal for a code editor = %q", got)
	}
}
