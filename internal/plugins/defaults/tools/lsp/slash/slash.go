package slash

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	lspserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/server"
	lsptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists the /lsp verbs.
const usage = "[@profile] [status | <server> | install <server> | install-all | which <server> | stop | add <name> <command> --types <exts> | " +
	"remove <server> | on <server> | off <server> | trust]"

// guide describes every /lsp verb.
const guide = "**/lsp** manages the language servers that check the code the agent writes, on the server's computer.\n\n" +
	"- `status` or bare: whether checks are on and how every language server stands\n" +
	"- `<server>`: one language server in full\n" +
	"- `install <server>` and `install-all`: install one server, or every missing server icebath can install\n" +
	"- `which <server>`: the program a server runs\n" +
	"- `stop`: stop the running servers, which start again on the next edit\n" +
	"- `add <name> <command> --types <exts>`: add a server of your own, such as `add mylsp --types .foo -- mylsp --stdio`\n" +
	"- `remove <server>`: remove a server you added, or clear your settings of a built-in one\n" +
	"- `on <server>` and `off <server>`: turn a server on or off\n" +
	"- `trust`: trust the folders the servers skipped, so their own toolchains may run\n\n" +
	"Everything but status, a server and which runs only from a client on the server's computer. Start with @profile to act on another " +
	"profile."

// Most lines of install output an answer shows when an install needs something.
const tail = 20

type commands struct {
	manager *lsptools.Servers
}

// Register adds /lsp to registry. manager is the language server manager LspService runs on, which /lsp runs on too.
func Register(registry *slash.Registry, manager *lsptools.Servers) {
	c := commands{manager: manager}
	registry.Register(slash.Commands{{Name: "lsp", Usage: usage, Help: "Check the code the agent writes with language servers",
		LocalOnly: true, Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("lsp"), Run: c.run}})
}

// run answers /lsp: how the language servers stand when bare, or what its verb says.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(rest); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, strings.TrimSpace(after)
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("lsp", usage, err.Error()))
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return guide, nil
	}
	given, err := slash.Parse("lsp", verb, usage, slash.Options{Values: "types"}, rest, words[min(1, len(words)):])
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.verb(ctx, cfg, call, verb, given))
}

// verb does what verb says with the words given after it.
func (c commands) verb(ctx context.Context, cfg *config.Config, call *slash.Call, verb string, given slash.Given) (string, error) {
	args := given.Words
	one := func(why string) (string, error) {
		if len(args) != 1 {
			return "", given.Wrong(why)
		}
		return args[0], nil
	}
	// Installing, adding, turning on and trusting let a program run on the server's computer, which LspService holds to CanLower.
	managing := func(lowers bool) error {
		if lowers {
			if err := server.Demand(ctx, server.CanLower, "/lsp "+verb); err != nil {
				return err
			}
		}
		return lspserver.Managing(ctx, cfg)
	}
	switch verb {
	case "", "status":
		if len(args) > 0 {
			return "", given.Wrong("/lsp " + verb + " takes nothing after it.")
		}
		return c.listed(cfg)
	case "which":
		id, err := one("Name one language server.")
		if err != nil {
			return "", err
		}
		path, err := c.manager.Which(cfg, id)
		if err != nil {
			return "", err
		}
		if path == "" {
			return id + " is not installed. Install it with /lsp install " + id + ".", nil
		}
		return id + " runs " + path + ".", nil
	case "install":
		id, err := one("Name one language server to install, or run /lsp install-all.")
		if err != nil {
			return "", err
		}
		if err := managing(true); err != nil {
			return "", err
		}
		var out output
		outcome, err := c.manager.Install(ctx, cfg, id, out.write)
		if err != nil {
			return "", err
		}
		return installed(outcome, out.String()), nil
	case "install-all":
		if len(args) > 0 {
			return "", given.Wrong("/lsp install-all takes nothing after it.")
		}
		if err := managing(true); err != nil {
			return "", err
		}
		var out output
		outcome := c.manager.InstallAll(ctx, cfg, out.write)
		return installed(outcome, out.String()), nil
	case "stop":
		if len(args) > 0 {
			return "", given.Wrong("/lsp stop takes nothing after it.")
		}
		if err := managing(false); err != nil {
			return "", err
		}
		stopped := c.manager.StopRunning(cfg)
		if stopped == 0 {
			return "No language server was running.", nil
		}
		return "Stopped " + strs.Count(stopped, "language server") + ". They start again on the next edit.", nil
	case "add":
		if len(args) < 2 || given.Value("types") == "" {
			return "", given.Wrong("Name the server, its command and the file extensions it checks, such as " +
				"/lsp add mylsp --types .foo -- mylsp --stdio.")
		}
		if err := managing(true); err != nil {
			return "", err
		}
		if err := c.manager.Add(cfg, args[0], given.Rest(1), given.Value("types")); err != nil {
			return "", err
		}
		return "Added the language server " + args[0] + ". It checks " + given.Value("types") + " files from the next edit on.", nil
	case "remove":
		id, err := one("Name the language server to remove.")
		if err != nil {
			return "", err
		}
		if err := managing(false); err != nil {
			return "", err
		}
		if err := c.manager.Remove(cfg, id); err != nil {
			return "", err
		}
		return "Removed the language server " + id + ", or cleared your settings of it when it is built in.", nil
	case "on", "off":
		id, err := one("Name the language server to turn " + verb + ".")
		if err != nil {
			return "", err
		}
		if err := managing(true); err != nil {
			return "", err
		}
		if err := c.manager.Turn(cfg, id, verb == "on"); err != nil {
			return "", err
		}
		return "Turned " + id + " " + verb + ".", nil
	case "trust":
		if len(args) > 0 {
			return "", given.Wrong("/lsp trust takes nothing after it. It trusts every folder the servers skipped.")
		}
		if err := managing(true); err != nil {
			return "", err
		}
		folders, err := c.manager.Trust(cfg)
		if err != nil {
			return "", err
		}
		return "Trusted " + strs.And(folders) + ". The language servers check code there from the next edit on.", nil
	}
	if len(args) > 0 {
		return "", slash.Wrong("lsp", usage, "/lsp has no verb "+strs.Typed(verb)+". Run /lsp help for every verb.")
	}
	return c.one(cfg, call, verb)
}

// listed says whether checks are on and how every language server of the profile stands.
func (c commands) listed(cfg *config.Config) (string, error) {
	report, err := c.manager.Report(cfg)
	if err != nil {
		return "", err
	}
	lines := []string{"Language server checks are off. Turn them on with " + lspconfig.Enabled + "."}
	if report.Checking {
		lines[0] = "Language server checks are on."
	}
	for _, s := range report.Servers {
		line := "- " + s.ID + ": " + s.State
		if s.Added {
			line += ", added by you"
		}
		if len(s.Running) > 0 {
			line += ", running in " + strs.And(s.Running)
		}
		lines = append(lines, line)
	}
	if len(report.Skipped) > 0 {
		lines = append(lines, "", "Skipped because they are not trusted: "+strs.And(report.Skipped)+". /lsp trust lets the servers check them.")
	}
	if report.ExcludesInvalid {
		lines = append(lines, "", lspconfig.ExcludeRoots+" is not a list of folders, so every folder is skipped.")
	}
	for _, warning := range report.Warnings {
		lines = append(lines, "⚠ "+strs.Full(warning))
	}
	return strings.Join(append(lines, "", "/lsp <server> shows one server, and /lsp install <server> installs one."), "\n"), nil
}

// one describes the language server id in full, and asks the caller's client for its view of that server.
func (c commands) one(cfg *config.Config, call *slash.Call, id string) (string, error) {
	report, err := c.manager.Report(cfg)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(report.Servers, func(s lsptools.ServerState) bool { return strings.EqualFold(s.ID, id) })
	if at < 0 {
		return "", slash.Wrong("lsp", usage, "/lsp has no verb or language server "+strs.Typed(id)+". Run /lsp for the servers, or /lsp help "+
			"for every verb.")
	}
	s := report.Servers[at]
	call.Open(slash.OpenView("lsp").WithArgument(s.ID))
	lines := []string{"**" + s.ID + "**: " + s.State}
	if s.Description != "" {
		lines = append(lines, strs.Full(s.Description))
	}
	if len(s.Extensions) > 0 {
		lines = append(lines, "Checks "+strings.Join(s.Extensions, ", ")+" files.")
	}
	switch {
	case s.Path != "":
		lines = append(lines, "Runs "+s.Path+".")
	case s.Install != "":
		lines = append(lines, strs.Full(s.Install))
	}
	if s.Added && s.Command != "" {
		lines = append(lines, "Its command is "+s.Command+".")
	}
	if s.StandsInFor != "" {
		lines = append(lines, "It stands in for "+s.StandsInFor+".")
	}
	for _, group := range []struct {
		said  string
		roots []string
	}{{"Running in", s.Running}, {"Failed in", s.Failed}, {"Skipped as not trusted in", s.Skipped}, {"Left to the project's own checker in", s.Declined}} {
		if len(group.roots) > 0 {
			lines = append(lines, group.said+" "+strs.And(group.roots)+".")
		}
	}
	if s.Retry != "" {
		lines = append(lines, "It tries again in "+s.Retry+".")
	}
	return strings.Join(lines, "\n"), nil
}

// output gathers the output of an install, which the installers write from more than one goroutine.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

// write adds text to the output.
func (o *output) write(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.text.WriteString(text)
}

// String returns the output gathered so far.
func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// installed says what an install did: the servers installed or already there, what still blocks the others, and the last lines of the
// install output when something does.
func installed(outcome lsptools.Outcome, output string) string {
	var lines []string
	for _, done := range outcome.Installed {
		if done.Already {
			lines = append(lines, fmt.Sprintf("- %s was already installed at %s.", done.Server, done.Path))
		} else {
			lines = append(lines, fmt.Sprintf("- %s is installed at %s.", done.Server, done.Path))
		}
	}
	if outcome.Done != "" {
		lines = append(lines, strs.Full(outcome.Done))
	}
	for _, need := range outcome.Needs {
		line := "⚠ " + strs.Full(need.Text)
		if need.Setting != "" {
			line += fmt.Sprintf(" Setting %s to %s avoids it.", need.Setting, need.Value)
		}
		lines = append(lines, line)
	}
	if len(outcome.Needs) > 0 {
		if kept := strings.Split(strings.TrimSpace(output), "\n"); len(kept) > 0 && kept[0] != "" {
			lines = append(lines, "", "```", strings.Join(kept[max(0, len(kept)-tail):], "\n"), "```")
		}
	}
	if len(lines) == 0 {
		return "Every language server icebath can install is already installed."
	}
	return strings.Join(lines, "\n")
}
