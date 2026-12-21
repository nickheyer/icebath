package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/surface"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
)

type stubRegistrant []Command

func (s stubRegistrant) Commands(*config.Config) []Command { return s }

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
	r.Register(stubRegistrant{{Name: "plan"}})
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

// TestUiActionBuildersAndProto verifies the UiAction builders, that WithArgument copies, and the protobuf form.
func TestUiActionBuildersAndProto(t *testing.T) {
	cases := []struct {
		action   *UiAction
		wantKind slashv1.UiActionKind
		target   string
		arg      string
	}{
		{OpenView("sandbox").WithArgument("docker"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, "sandbox", "docker"},
		{OpenArea("general"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA, "general", ""},
		{OpenSetting("theme.style"), slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING, "theme.style", ""},
		{ClientAction("palette").WithArgument("theme"), slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, "palette", "theme"},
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
	if got := ActionFeature("redraw"); got != "action.redraw" {
		t.Errorf("ActionFeature(redraw) = %q, want action.redraw", got)
	}
}

// TestUiActionIsPartOfWhatACommandRuns verifies that a call asks the client for what the listing promised: a Run that asked for
// something itself wins, a bare call asks for the listed UiAction, and a command with no Run only asks and answers with no text.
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
		{Name: "palette", UiAction: ClientAction("palette")},
		{Name: "fixed", UiAction: OpenArea("fixed-area").WithArgument("pinned")},
	})
	run := func(line string) (string, *Call, Command) {
		t.Helper()
		cmd, arg, ok := r.Command(cfg, line)
		if !ok {
			t.Fatalf("Command(%s) unmatched", line)
		}
		call := &Call{Argument: arg, Config: cfg}
		out, err := cmd.Run(t.Context(), call)
		if err != nil {
			t.Fatalf("%s Run error: %v", line, err)
		}
		return out, call, cmd
	}

	out, call, _ := run("/settings general")
	if out != "General settings." || call.UiAction == nil || call.UiAction.Kind != UiActionOpenArea || call.UiAction.Target != "general" {
		t.Errorf("/settings general = %q with %+v, want its own OpenArea(general)", out, call.UiAction)
	}
	out, call, _ = run("/settings")
	if out != "Settings." || call.UiAction == nil || call.UiAction.Kind != UiActionOpenView || call.UiAction.Target != "settings" {
		t.Errorf("bare /settings = %q with %+v, want the listed OpenView(settings)", out, call.UiAction)
	}
	out, call, _ = run("/settings other")
	if out != "Settings." || call.UiAction != nil {
		t.Errorf("/settings other = %q with %+v, want text and no UiAction", out, call.UiAction)
	}

	out, call, palette := run("/palette theme")
	if out != "" {
		t.Errorf("/palette output = %q, want no text for a client action", out)
	}
	if call.UiAction == nil || call.UiAction.Kind != UiActionClientAction || call.UiAction.Target != "palette" || call.UiAction.Argument != "theme" {
		t.Errorf("/palette call.UiAction = %+v, want ClientAction(palette, theme)", call.UiAction)
	}
	if palette.UiAction.Argument != "" {
		t.Errorf("the listed UiAction of /palette was changed by a call: %+v", palette.UiAction)
	}
	if !slices.Equal(palette.Needs, []string{"action.palette"}) {
		t.Errorf("/palette Needs = %v, want [action.palette]", palette.Needs)
	}

	_, call, fixed := run("/fixed ignored")
	if call.UiAction == nil || call.UiAction.Argument != "pinned" {
		t.Errorf("/fixed call.UiAction = %+v, want Argument pinned", call.UiAction)
	}
	if len(fixed.Needs) != 0 {
		t.Errorf("/fixed Needs = %v, want none for an action a client may ignore", fixed.Needs)
	}
}

// TestRefusalIsTheOneRule verifies who is offered a command: by folder, by surface, by client kind, and by declared client feature.
func TestRefusalIsTheOneRule(t *testing.T) {
	cfg := testConfig(t, config.Sections{{
		Key:   "slashtest",
		Title: "Slash test",
		About: "Settings the slash tests read",
		Settings: []config.Setting{
			{Key: "slashtest.chat_verbose", Title: "Chat verbose", About: "Turns the test command on in chats.", Default: false},
			{Key: "slashtest.mouse", Title: "Mouse", About: "A setting only a terminal has.", Default: "on",
				Clients: []string{config.ClientTUI}},
		},
	}})
	r := &Registry{}
	r.Register(stubRegistrant{
		{Name: "status", Help: "Show status"},
		{Name: "palette", Help: "Open palette", LocalOnly: true, UiAction: ClientAction("palette")},
		{Name: "verbose", Help: "Adjust verbosity", ChatGate: "slashtest.chat_verbose"},
		{Name: "nocli", Help: "Off on the command line", Off: []string{"cli"}},
		{Name: "mouse", Help: "Mouse tracking", LocalOnly: true, UiAction: OpenSetting("slashtest.mouse")},
		{Name: "keys", Help: "Shortcuts", LocalOnly: true, Setting: "slashtest.mouse", UiAction: OpenView("keys")},
	})
	offered := func(client surface.Client) []string {
		var out []string
		for _, c := range r.Offered(cfg, client, "") {
			out = append(out, c.Name)
		}
		return out
	}
	terminal := surface.Client{Surface: "tui", Kind: "tui", Features: []string{"action.palette"}}
	cases := []struct {
		name   string
		client surface.Client
		want   []string
	}{
		{"whole catalog for no surface", surface.Client{}, []string{"status", "palette", "verbose", "nocli", "mouse", "keys"}},
		{"terminal that declared the palette", terminal, []string{"status", "palette", "verbose", "nocli", "mouse", "keys"}},
		{"terminal by surface alone has no client action", surface.Client{Surface: "TUI"}, []string{"status", "verbose", "nocli", "mouse", "keys"}},
		{"web client is no terminal", surface.Client{Surface: "web", Features: []string{"action.palette"}}, []string{"status", "palette", "verbose", "nocli"}},
		{"declared kind wins over the surface", surface.Client{Surface: "tui", Kind: "webapp"}, []string{"status", "verbose", "nocli"}},
		{"oneshot is the command line", surface.Client{Surface: "oneshot"}, []string{"status", "verbose"}},
		{"chat app", surface.Client{Surface: "telegram"}, []string{"status", "nocli"}},
		// A code editor is no icebath client, and has no chat for a chat-gated command to act on.
		{"code editor", surface.Client{Surface: surface.ACP}, []string{"status", "nocli"}},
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
	if got := byName["mouse"].Clients(cfg); !slices.Equal(got, []string{"tui"}) {
		t.Errorf("mouse Clients = %v, want [tui] from the setting it opens", got)
	}
	if got := byName["mouse"].Refusal(cfg, surface.Client{Surface: "web"}, ""); got != "/mouse works only in a terminal client." {
		t.Errorf("mouse refusal for web = %q", got)
	}
	if got := byName["palette"].Refusal(cfg, surface.Client{Surface: "web"}, ""); got == "" {
		t.Error("palette is offered to a client that did not declare action.palette")
	}
	if got := byName["palette"].Refusal(cfg, surface.Client{Surface: "telegram"}, ""); got == "" {
		t.Error("a local command is offered to a chat app")
	}

	// Completion and suggestion follow the same rule.
	if offers := r.Complete(t.Context(), cfg, "/pal", Where{Platform: "telegram"}).Offers; len(offers) != 0 {
		t.Errorf("Complete(/pal, telegram) = %+v, want empty", offers)
	}
	if offers := r.Complete(t.Context(), cfg, "/pal", Where{Client: terminal}).Offers; len(offers) != 1 || offers[0].Shown != "/palette" {
		t.Errorf("Complete(/pal, terminal) = %+v, want [/palette]", offers)
	}
	if offers := r.Complete(t.Context(), cfg, "/pal", Where{Platform: "web"}).Offers; len(offers) != 0 {
		t.Errorf("Complete(/pal, undeclared web) = %+v, want empty", offers)
	}
	if got := r.Suggest(t.Context(), cfg, "/pal", Where{Client: terminal}); got.Suffix != "ette" {
		t.Errorf("Suggest(/pal, terminal) = %+v, want suffix ette", got)
	}
	if got := r.Suggest(t.Context(), cfg, "/mou", Where{Platform: "web"}); got.Suffix != "" {
		t.Errorf("Suggest(/mou, web) = %+v, want empty", got)
	}

	// Turning the chat setting on offers the gated command to a chat app, and a local command stays out.
	if err := cfg.Set("slashtest.chat_verbose", true); err != nil {
		t.Fatal(err)
	}
	if got := offered(surface.Client{Surface: "telegram"}); !slices.Equal(got, []string{"status", "verbose", "nocli"}) {
		t.Errorf("chat app after the gate is on = %v, want status, verbose and nocli", got)
	}
	// The gate opens chat apps alone: a surface with no chat thread is still not offered what could only fail there.
	for _, place := range []string{surface.ACP, surface.Webhook, surface.Subagent} {
		if got := offered(surface.Client{Surface: place}); !slices.Equal(got, []string{"status", "nocli"}) {
			t.Errorf("%s after the gate is on = %v, want status and nocli", place, got)
		}
	}
	if got := byName["verbose"].Refusal(cfg, surface.Client{Surface: surface.ACP}, ""); got != "/verbose works in an icebath client, on the command line and in chat apps." {
		t.Errorf("verbose refusal for a code editor = %q", got)
	}
}
