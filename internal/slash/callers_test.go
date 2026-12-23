package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

// The callers the rules tell apart, each with a link that is known.
var (
	here   = Caller{Client: surface.Client{Surface: surface.TUI}, Link: Link{Known: true, Here: true}}
	away   = Caller{Client: surface.Client{Surface: surface.Web}, Link: Link{Known: true}}
	scoped = Caller{Client: surface.Client{Surface: surface.Web}, Link: Link{Known: true, Scoped: true, Ticketed: true}}
	chat   = Caller{Client: surface.Client{Surface: "telegram"}, Link: Link{Known: true}}
	agent  = Caller{Client: surface.Client{Surface: surface.Local}, Link: Link{Known: true, Agent: true, Ticketed: true,
		Capabilities: []string{server.CanRead}}}
	limited  = Caller{Client: surface.Client{Surface: surface.TUI}, Link: Link{Known: true, Here: true}, Chat: true}
	unknown  = Caller{Client: surface.Client{Surface: surface.TUI}}
	lowering = Caller{Client: surface.Client{Surface: surface.TUI}, Link: Link{Known: true, Ticketed: true,
		Capabilities: []string{server.CanLower}}}
)

// TestTheKindOfACaller verifies what kind of caller each caller is: an agent's ticket whatever its surface, a chat app or a sender a chat
// app limits, a client on the server's computer or elsewhere, and every kind its surface allows when its link is not known.
func TestTheKindOfACaller(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller Caller
		want   Callers
	}{
		{"client here", here, Here},
		{"client away", away, Away},
		{"client with a profile ticket", scoped, Away},
		{"chat app", chat, Chats},
		{"code editor", Caller{Client: surface.Client{Surface: surface.ACP}, Link: Link{Known: true}}, Chats},
		{"agent", agent, Agents},
		{"limited sender", limited, Chats},
		{"no surface over an in-process link", Caller{Link: Link{Known: true, Here: true}}, Here},
		{"unknown link", unknown, Here | Away | Agents},
		{"chat app with an unknown link", Caller{Client: surface.Client{Surface: "telegram"}}, Chats},
	} {
		if got := tc.caller.Kind(); got != tc.want {
			t.Errorf("%s: Kind() = %b, want %b", tc.name, got, tc.want)
		}
	}
	if got := (Here | Chats).Proto(); !slices.Equal(got, []slashv1.CallerKind{slashv1.CallerKind_CALLER_KIND_HERE,
		slashv1.CallerKind_CALLER_KIND_CHAT}) {
		t.Errorf("(Here|Chats).Proto() = %v", got)
	}
}

// TestVerbOfReadsTheVerbACommandReads verifies that the verb words of an argument are its words from the verb on, without the profile
// and option words before it, in lower case, read as a command reads its words, so quoting a verb does not hide it.
func TestVerbOfReadsTheVerbACommandReads(t *testing.T) {
	for argument, want := range map[string]string{
		"":                        "",
		"reset":                   "reset",
		"  Reset now":             "reset now",
		"@work reset":             "reset",
		"--yes stop":              "stop",
		`"reset" everything`:      "reset everything",
		`"blank   apply"`:         "blank apply",
		"@work @home --x":         "",
		`"unbalanced reset`:       "unbalanced reset",
		"setup\nmore words here":  "setup more words here",
		"@work value KEY --clear": "value key --clear",
		"value KEY @x":            "value key @x",
	} {
		if got := VerbOf(argument); got != want {
			t.Errorf("VerbOf(%q) = %q, want %q", argument, got, want)
		}
	}
}

// keeper is a command whose rules cover every kind of restriction: the whole command to icebath's clients, one verb to the server's
// computer, one to a connection that reaches every profile, one to a ticket that carries a capability, and one open to chat apps too.
func keeper() Command {
	return Command{Name: "keeper", Usage: "[@profile] [list|reset|install <name>|serve|lower]", Run: answer("Kept."),
		Who: []Who{
			{Callers: Clients | Agents, Because: "changes this profile"},
			{Verbs: []string{"reset", "wipe"}, Callers: Here, Because: "erases notes for good"},
			{Verbs: []string{"serve"}, Host: true, Because: "acts on the whole server"},
			{Verbs: []string{"lower"}, Grant: server.CanLower},
		}}
}

// TestWhoKeepsACommandAndItsVerbs verifies the kinds of caller a command and each of its verbs admit, the refusal each caller gets in the
// rule's own words, and the verbs each caller is listed.
func TestWhoKeepsACommandAndItsVerbs(t *testing.T) {
	command := keeper()
	if got := command.Admits(""); got != Clients|Agents {
		t.Errorf("Admits() = %b, want icebath's clients and agents", got)
	}
	if got := command.Admits("RESET"); got != Here {
		t.Errorf("Admits(RESET) = %b, want the server's computer alone", got)
	}
	if got := (Command{Name: "plain"}).Admits(""); got != Here|Away|Chats {
		t.Errorf("a command with no rule admits %b, want every caller but an agent", got)
	}
	if got := (Command{Name: "local", LocalOnly: true}).Admits(""); got != Clients {
		t.Errorf("a LocalOnly command admits %b, want icebath's clients", got)
	}
	if rule := command.Rule("serve"); !rule.Host || rule.Callers != Clients|Agents || rule.Grant != "" {
		t.Errorf("Rule(serve) = %+v, want the whole command's callers and Host", rule)
	}
	if rule := command.Rule("lower"); rule.Grant != server.CanLower || rule.Host {
		t.Errorf("Rule(lower) = %+v, want the grant alone", rule)
	}

	for _, tc := range []struct {
		name   string
		caller Caller
		verb   string
		want   string
	}{
		{"client here, bare", here, "", ""},
		{"client away, bare", away, "", ""},
		{"chat, bare", chat, "", "/keeper changes this profile, so it runs only from an icebath client or from a process the agent started."},
		{"limited sender, bare", limited, "", "/keeper changes this profile, so it runs only from an icebath client or from a process the " +
			"agent started."},
		{"agent, bare", agent, "", ""},
		{"client here, reset", here, "reset", ""},
		{"client away, reset", away, "reset", "/keeper reset erases notes for good, so it runs only from an icebath client on the server's " +
			"computer."},
		{"client away, alias", away, "Wipe", "/keeper wipe erases notes for good, so it runs only from an icebath client on the server's " +
			"computer."},
		{"agent, reset", agent, "reset", "/keeper reset erases notes for good, which a process the agent started may not do."},
		{"unknown link, reset", unknown, "reset", ""},
		{"client with a profile ticket, serve", scoped, "serve", "/keeper serve acts on the whole server, so it runs only on a " +
			"connection that reaches every profile of this server."},
		{"client away, serve", away, "serve", ""},
		{"agent, lower", agent, "lower", "This connection's ticket does not carry the grant protections:lower, which /keeper lower needs."},
		{"client with the grant, lower", lowering, "lower", ""},
		{"client with no ticket, lower", away, "lower", ""},
	} {
		if got := command.Kept(tc.caller, tc.verb); got != tc.want {
			t.Errorf("%s: Kept() = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := (Command{Name: "plain"}).Kept(agent, ""); got != "A process the agent started may not run /plain." {
		t.Errorf("a command with no rule kept from an agent says %q", got)
	}

	verbs := func(caller Caller) []string {
		var out []string
		for _, verb := range command.Verbs(caller) {
			out = append(out, verb.Word)
		}
		return out
	}
	if got, want := verbs(here), []string{"list", "reset", "install", "serve", "lower", "wipe"}; !slices.Equal(got, want) {
		t.Errorf("verbs for a client here = %v, want %v", got, want)
	}
	if got, want := verbs(away), []string{"list", "install", "serve", "lower"}; !slices.Equal(got, want) {
		t.Errorf("verbs for a client away = %v, want %v", got, want)
	}
	// A ticket for one profile reaches no other profile and carries no capability it was not minted with.
	if got, want := verbs(scoped), []string{"list", "install"}; !slices.Equal(got, want) {
		t.Errorf("verbs for a client with a profile ticket = %v, want %v", got, want)
	}
	if got := verbs(chat); len(got) != 0 {
		t.Errorf("verbs for a chat app = %v, want none: the command is kept from it", got)
	}
	if listed := command.Verbs(here); listed[1].Who.Callers != Here {
		t.Errorf("the listed reset verb admits %b, want the server's computer alone", listed[1].Who.Callers)
	}
}

// TestTheRunRefusesWhatTheRulesKeep verifies that a command's run refuses, before it does anything, a caller its rules keep from it or
// from the verb its argument starts with, reading the connection from the request, and holds a verb that asks for a grant to the grant.
func TestTheRunRefusesWhatTheRulesKeep(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	ran := 0
	command := keeper()
	command.Run = func(context.Context, *Call) (string, error) {
		ran++
		return "Kept.", nil
	}
	r.Register(stubRegistrant{command, {Name: "plain", Run: answer("Plain.")}})
	run := func(ctx context.Context, line string, call *Call) (string, error) {
		t.Helper()
		found, argument, ok := r.Command(cfg, line)
		if !ok {
			t.Fatalf("Command(%s) unmatched", line)
		}
		call.Argument, call.Config = argument, cfg
		return found.Run(ctx, call)
	}

	// A request with no connection behind it is a client away from the server's computer.
	if said, err := run(t.Context(), "/keeper list", &Call{Platform: surface.Web}); err != nil || said != "Kept." {
		t.Errorf("/keeper list from a client away = (%q, %v), want it run", said, err)
	}
	for _, tc := range []struct {
		line string
		call *Call
		want string
	}{
		{"/keeper reset", &Call{Platform: surface.Web}, "/keeper reset erases notes for good, so it runs only from an icebath client on " +
			"the server's computer."},
		{"/keeper @work \"reset\"", &Call{Platform: surface.Web}, "/keeper reset erases notes for good, so it runs only from an icebath " +
			"client on the server's computer."},
		{"/keeper list", &Call{Platform: "telegram"}, "/keeper changes this profile, so it runs only from an icebath client or from a " +
			"process the agent started."},
		{"/keeper list", &Call{Platform: surface.Web, Commands: []string{"keeper"}}, "/keeper changes this profile, so it runs only from " +
			"an icebath client or from a process the agent started."},
	} {
		before := ran
		if _, err := run(t.Context(), tc.line, tc.call); err == nil || err.Error() != tc.want {
			t.Errorf("%s from %s = %v, want %q", tc.line, tc.call.Platform, err, tc.want)
		}
		if ran != before {
			t.Errorf("%s from %s ran the command before it was refused", tc.line, tc.call.Platform)
		}
	}
	if said, err := run(t.Context(), "/plain", &Call{Platform: "telegram"}); err != nil || said != "Plain." {
		t.Errorf("/plain from a chat app = (%q, %v), want a command with no rule run for it", said, err)
	}

	// A runner asks the same rule before the command does anything (RefusesCall).
	found, _, _ := r.Command(cfg, "/keeper")
	if got := found.RefusesCall(cfg, away, "", "@work reset"); !strings.HasPrefix(got, "/keeper reset erases notes for good") {
		t.Errorf("RefusesCall(away, reset) = %q", got)
	}
	if got := found.RefusesCall(cfg, here, "", "@work reset"); got != "" {
		t.Errorf("RefusesCall(here, reset) = %q, want it offered", got)
	}
	if got := found.Refuses(cfg, chat, ""); got == "" {
		t.Error("Refuses(chat) offered a command its rules keep to icebath's clients")
	}
	// A rule that needs the connection is left to the run when the caller is known by its client alone.
	if got := found.Refusal(cfg, surface.Client{Surface: surface.Web}, ""); got != "" {
		t.Errorf("Refusal(web) = %q, want it offered", got)
	}
}

// TestTheRunReadsTheConnectionOfTheRequest verifies that the run of a command reads the caller's connection from the request: a ticket
// this computer's control channel minted for one profile is a client on the server's computer whose connection reaches no other profile
// and carries none of the interactive capabilities, so a verb that acts on the whole server and one that asks for a grant are refused to
// it, and the rest runs, the verb kept to the server's computer included.
func TestTheRunReadsTheConnectionOfTheRequest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	r := &Registry{}
	ran := 0
	command := keeper()
	command.Run = func(context.Context, *Call) (string, error) {
		ran++
		return "Kept.", nil
	}
	r.Register(stubRegistrant{command})
	run := func(ctx context.Context, line string) (string, error) {
		t.Helper()
		found, argument, ok := r.Command(cfg, line)
		if !ok {
			t.Fatalf("Command(%s) unmatched", line)
		}
		return found.Run(ctx, &Call{Argument: argument, Config: cfg, Platform: surface.Web})
	}
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		link := LinkOf(ctx)
		if !link.Known || !link.Here || link.Agent || !link.Scoped || !link.Ticketed || link.Carries(server.CanLower) {
			t.Errorf("LinkOf(a profile ticket) = %+v, want a known, scoped ticket on this computer without %s", link, server.CanLower)
		}
		for line, want := range map[string]string{
			"/keeper serve": "/keeper serve acts on the whole server, so it runs only on a connection that reaches every profile of " +
				"this server.",
			"/keeper lower": "This connection's ticket does not carry the grant protections:lower, which /keeper lower needs.",
		} {
			before := ran
			if _, err := run(ctx, line); err == nil || err.Error() != want {
				t.Errorf("%s over a profile ticket = %v, want %q", line, err, want)
			}
			if ran != before {
				t.Errorf("%s over a profile ticket ran the command before it was refused", line)
			}
		}
		for _, line := range []string{"/keeper list", "/keeper reset"} {
			if said, err := run(ctx, line); err != nil || said != "Kept." {
				t.Errorf("%s over a profile ticket = (%q, %v), want it run", line, said, err)
			}
		}
	})
}

// TestCompletionLeavesOutTheVerbsACallerMayNotRun verifies that completion and suggestion offer a caller only the verbs it may run, after
// an "@profile" word too, and every verb when the connection is not known.
func TestCompletionLeavesOutTheVerbsACallerMayNotRun(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	r.Register(stubRegistrant{keeper()})
	shown := func(line string, where Where) []string {
		t.Helper()
		var out []string
		for _, offer := range r.Complete(t.Context(), cfg, line, where).Offers {
			out = append(out, offer.Shown)
		}
		return out
	}
	hereWhere := Where{Platform: surface.TUI, Link: Link{Known: true, Here: true}}
	awayWhere := Where{Platform: surface.Web, Link: Link{Known: true}}
	if got := shown("/keeper re", hereWhere); !slices.Equal(got, []string{"reset"}) {
		t.Errorf("Complete(/keeper re) here = %v, want [reset]", got)
	}
	if got := shown("/keeper re", awayWhere); slices.Contains(got, "reset") {
		t.Errorf("Complete(/keeper re) away = %v, want reset left out", got)
	}
	if got := shown("/keeper @work re", awayWhere); slices.Contains(got, "reset") {
		t.Errorf("Complete(/keeper @work re) away = %v, want reset left out", got)
	}
	if got := shown("/keeper re", Where{Platform: surface.Web}); !slices.Equal(got, []string{"reset"}) {
		t.Errorf("Complete(/keeper re) with no known connection = %v, want [reset]", got)
	}
	if got := r.Suggest(t.Context(), cfg, "/keeper res", hereWhere); got.Suffix != "et" {
		t.Errorf("Suggest(/keeper res) here = %+v, want et", got)
	}
	if got := r.Suggest(t.Context(), cfg, "/keeper res", awayWhere); got.Suffix != "" {
		t.Errorf("Suggest(/keeper res) away = %+v, want nothing", got)
	}
	if got := shown("/kee", Where{Platform: "telegram", Link: Link{Known: true}}); len(got) != 0 {
		t.Errorf("Complete(/kee) for a chat app = %v, want nothing", got)
	}
}

// TestARuleThatLowersAProtectionHoldsTheSender verifies that a command a chat sender rides with is a chat sender's whatever surface it
// names, and that a verb whose grant lowers a protection is refused, before the command runs, to a sender who may not lower one.
func TestARuleThatLowersAProtectionHoldsTheSender(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	ran := 0
	r.Register(stubRegistrant{{Name: "vault", Usage: "[status|off|wipe]", Run: func(context.Context, *Call) (string, error) {
		ran++
		return "Done.", nil
	}, Who: []Who{
		{Verbs: []string{"off"}, Grant: server.CanLower, Because: "turns the vault off"},
		{Verbs: []string{"wipe"}, Callers: Clients, Because: "erases the vault"},
	}}})
	command, _, _ := r.Command(cfg, "/vault")
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	held := tools.WithGuard(t.Context(), why)
	if _, err := command.Run(held, &Call{Argument: "off", Config: cfg, Platform: surface.Web}); err == nil ||
		err.Error() != "/vault off turns the vault off, so it was not run. "+why {
		t.Errorf("/vault off from a sender who may not lower a protection = %v", err)
	}
	if said, err := command.Run(held, &Call{Argument: "status", Config: cfg, Platform: surface.Web}); err != nil || said != "Done." {
		t.Errorf("/vault status from the same sender = (%q, %v), want it run", said, err)
	}
	if said, err := command.Run(t.Context(), &Call{Argument: "off", Config: cfg, Platform: surface.Web}); err != nil || said != "Done." {
		t.Errorf("/vault off from a client with no ticket = (%q, %v), want it run", said, err)
	}
	authored := tools.WithAuthor(t.Context(), tools.Author{ID: "user-a", Name: "User A"})
	if _, err := command.Run(authored, &Call{Argument: "wipe", Config: cfg, Platform: surface.Web}); err == nil ||
		err.Error() != "/vault wipe erases the vault, so it runs only from an icebath client." {
		t.Errorf("/vault wipe carrying a chat sender = %v, want it refused as a chat sender's", err)
	}
	if ran != 2 {
		t.Errorf("the command ran %d times, want only the two calls it admitted", ran)
	}
}

// TestAVerbOfSeveralWordsIsAFormOfItsFirst verifies that a rule for a verb of several words keeps that form of the verb alone: the verb
// by itself, and with other words, stays open to every caller, and the form is listed and completed only to a caller it admits.
func TestAVerbOfSeveralWordsIsAFormOfItsFirst(t *testing.T) {
	command := Command{Name: "setup", Usage: "[status|blank [apply]]", Run: answer("Set up."),
		Who: []Who{{Verbs: []string{"blank apply"}, Callers: Clients, Because: "rewrites this profile's settings"}}}
	for verb, want := range map[string]string{
		"blank":           "",
		"blank later":     "",
		"blank apply":     "/setup blank apply rewrites this profile's settings, so it runs only from an icebath client.",
		"BLANK Apply now": "/setup blank apply rewrites this profile's settings, so it runs only from an icebath client.",
	} {
		if got := command.Kept(chat, verb); got != want {
			t.Errorf("Kept(chat, %q) = %q, want %q", verb, got, want)
		}
		if got := command.Kept(away, verb); got != "" {
			t.Errorf("Kept(away, %q) = %q, want it run", verb, got)
		}
	}
	listed := func(caller Caller) []string {
		var out []string
		for _, verb := range command.Verbs(caller) {
			out = append(out, verb.Word)
		}
		return out
	}
	if got, want := listed(away), []string{"status", "blank", "blank apply"}; !slices.Equal(got, want) {
		t.Errorf("verbs for a client = %v, want %v", got, want)
	}
	if got, want := listed(chat), []string{"status", "blank"}; !slices.Equal(got, want) {
		t.Errorf("verbs for a chat app = %v, want %v", got, want)
	}
	cfg := testConfig(t)
	r := &Registry{}
	r.Register(stubRegistrant{command})
	offered := func(where Where) []string {
		var out []string
		for _, offer := range r.Complete(t.Context(), cfg, "/setup blank ", where).Offers {
			out = append(out, offer.Shown)
		}
		return out
	}
	if got := offered(Where{Platform: surface.Web, Link: Link{Known: true}}); !slices.Equal(got, []string{"apply"}) {
		t.Errorf("Complete(/setup blank ) for a client = %v, want [apply]", got)
	}
	if got := offered(Where{Platform: "telegram", Link: Link{Known: true}}); slices.Contains(got, "apply") {
		t.Errorf("Complete(/setup blank ) for a chat app = %v, want apply left out", got)
	}
	ran, _, _ := r.Command(cfg, "/setup")
	if _, err := ran.Run(t.Context(), &Call{Argument: "blank apply", Config: cfg, Platform: "telegram"}); err == nil {
		t.Error("/setup blank apply ran for a chat app")
	}
	if said, err := ran.Run(t.Context(), &Call{Argument: "blank", Config: cfg, Platform: "telegram"}); err != nil || said != "Set up." {
		t.Errorf("/setup blank for a chat app = (%q, %v), want it run", said, err)
	}

	// A word "*" stands for any one word and "..." for any number of words, and a refusal names the words the call gave.
	erase := Command{Name: "memory", Usage: "[reset [all|notes]|setup <service>]", Run: answer("Erased."), Who: []Who{
		{Verbs: []string{"reset ... confirm"}, Callers: Clients, Because: "erases notes for good"},
		{Verbs: []string{"setup *", "reset notes"}, Callers: Clients, Because: "saves keys"},
	}}
	for verb, want := range map[string]string{
		"reset":                     "",
		"reset all":                 "",
		"setup":                     "",
		"reset confirm":             "/memory reset confirm erases notes for good, so it runs only from an icebath client.",
		"reset all confirm":         "/memory reset all confirm erases notes for good, so it runs only from an icebath client.",
		"reset all --quiet confirm": "/memory reset all --quiet confirm erases notes for good, so it runs only from an icebath client.",
		"setup mem0 key=1":          "/memory setup mem0 saves keys, so it runs only from an icebath client.",
	} {
		if got := erase.Kept(chat, verb); got != want {
			t.Errorf("Kept(chat, %q) = %q, want %q", verb, got, want)
		}
	}
	var forms []string
	for _, verb := range erase.Verbs(away) {
		forms = append(forms, verb.Word)
	}
	if want := []string{"reset", "setup", "reset notes"}; !slices.Equal(forms, want) {
		t.Errorf("verbs of /memory for a client = %v, want %v, with no form that has \"*\" or \"...\" in it", forms, want)
	}
	// A form a rule excepts is matched against the whole of the verb words, so it opens that form alone.
	hub := Command{Name: "skills", Usage: "[tap [list|add <repo>]|snapshot [export|import]]", Run: answer("Done."), Who: []Who{
		{Verbs: []string{"tap *"}, Except: []string{"tap list ..."}, Callers: Clients, Because: "changes the skill sources"},
		{Verbs: []string{"snapshot"}, Except: []string{"snapshot export -"}, Callers: Clients, Because: "writes a file"},
	}}
	for verb, refused := range map[string]bool{"tap": false, "tap list": false, "tap list more": false, "tap add repo": true,
		"snapshot export -": false, "snapshot export - more": true, "snapshot": true, "snapshot import file": true} {
		if got := hub.Kept(chat, verb) != ""; got != refused {
			t.Errorf("Kept(chat, %q) refuses = %v, want %v", verb, got, refused)
		}
	}
	for _, tc := range []struct {
		words, pattern string
		n              int
		ok             bool
	}{
		{"reset confirm", "reset ... confirm", 2, true},
		{"reset all notes confirm now", "reset ... confirm", 4, true},
		{"reset all", "reset ... confirm", 0, false},
		{"tools srv off a on b", "tools * ... on", 5, true},
		{"tools srv off a", "tools * ... on", 0, false},
		{"setup", "setup *", 0, false},
	} {
		n, ok := fits(strings.Fields(tc.words), strings.Fields(tc.pattern))
		if n != tc.n || ok != tc.ok {
			t.Errorf("fits(%q, %q) = (%d, %v), want (%d, %v)", tc.words, tc.pattern, n, ok, tc.n, tc.ok)
		}
	}
}

// TestArgumentRequiredReadsTheUsage verifies that a command needs an argument when nothing of its usage is optional.
func TestArgumentRequiredReadsTheUsage(t *testing.T) {
	for usage, want := range map[string]bool{"": false, "[instruction]": false, "<message>": true, "[@profile] <words>": true,
		"[list|add <name>]": false, "add|remove <name>": true} {
		if got := (Command{Name: "x", Usage: usage}).ArgumentRequired(); got != want {
			t.Errorf("ArgumentRequired(%q) = %v, want %v", usage, got, want)
		}
	}
}
