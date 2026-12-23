package slash

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage syntax for /mcp.
const serversUsage = "[@profile] [list | show <server> | test <server> | on <server> | off <server> | tools <server> [on|off <tool>...] | " +
	"add <name> (<command> [args...] | <address>) | install <entry> [NAME=value...] | catalog | remove <server> | " +
	"connect <server> (command <cmd> [args...] | address <url> | signin <url>) | value <NAME> [<value> | --clear] | values | " +
	"sign-in <server> [browser | code] | sign-in-all | sign-out <server> | sign-out-all | serve [on | off]]"

// What /mcp help answers.
const serversGuide = "**/mcp**: the MCP servers of this profile, and icebath serving MCP to other programs.\n" +
	"\n" +
	"  `/mcp`, `list`                             Every server, its state and its tool filter\n" +
	"  `show <server>`, `test <server>`           One server, or connect to it once and list its tools\n" +
	"  `on <server>`, `off <server>`              Turn a server on or off\n" +
	"  `tools <server> [on|off <tool>...]`        Its tools and which are on, or turn tools on and off\n" +
	"  `add <name> <command> [args...]`           Add a server the server's computer runs. --env NAME=value gives it a variable\n" +
	"  `add <name> <address>`                     Add a server at an address. --token <token> gives its key, --signin signs in with OAuth\n" +
	"  `install <entry> [NAME=value...]`          Install a catalog entry with the values it asks for\n" +
	"  `catalog`                                  The catalog entries and what each needs\n" +
	"  `remove <server> [--purge]`                Remove a server, and with --purge the folder its install cloned\n" +
	"  `connect <server> command|address|signin`  Change how a server is reached\n" +
	"  `value <NAME> [<value> | --clear]`         Whether a value is set, or set or clear it\n" +
	"  `values`                                   The names of the saved values\n" +
	"  `sign-in <server> [browser|code]`          Sign in to a server, or to every server that signs in with OAuth with sign-in-all\n" +
	"  `sign-out <server>`, `sign-out-all`        Clear saved sign-ins\n" +
	"  `serve [on|off]`                           The address and key another program reaches this profile's MCP endpoint with\n" +
	"\n" +
	"add and install also take --replace, to replace a server of the same name, and --include <tool>, to turn on only the tools named. " +
	"add takes --timeout <seconds> for the first connection and --keep, to save a server that does not answer, turned off. Start with " +
	"@profile to act on another profile."

// Most tools a /mcp test or /mcp tools lists by name before summing up the rest.
const testedShown = 20

// changing is what the /mcp verbs a chat app may not send do, as their refusal says it.
const changing = "changes this profile's MCP servers, their sign-ins or their values"

// fromChat reports whether the call comes from a chat app, or from a sender a chat app limits to some commands.
func fromChat(call *slash.Call) bool {
	return call.Commands != nil || !access.Local(call.Platform)
}

// servers answers /mcp: it lists the profile's MCP servers, or does what its verb says.
func (c commands) servers(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest, err := c.profileOf(ctx, call)
	if err != nil {
		return "", err
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("mcp", serversUsage, err.Error()))
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return serversGuide, nil
	}
	given, err := slash.Parse("mcp", verb, serversUsage, slash.Options{Flags: "replace keep signin purge clear", Values: "token timeout name",
		Lists: "env include"}, rest, words[min(1, len(words)):])
	if err != nil {
		return slash.Answered("", err)
	}
	// Who may change the servers, their sign-ins and values, or serve MCP is the command's rules (Who).
	return slash.Answered(c.run(ctx, cfg, call, verb, given.Words, given))
}

// run does what verb says with the words and options given after it.
func (c commands) run(ctx context.Context, cfg *config.Config, call *slash.Call, verb string, args []string, given slash.Given) (string,
	error) {
	switch verb {
	case "", "list":
		if len(args) > 0 {
			break
		}
		return c.listed(cfg), nil
	case "catalog":
		if len(args) > 0 {
			break
		}
		return c.catalog(cfg), nil
	case "values":
		if len(args) > 0 {
			break
		}
		kept, _ := c.manager.Listing(cfg)
		if len(kept) == 0 {
			return "No values are saved. Save one with /mcp value <NAME> <value>.", nil
		}
		return "Saved values: " + strings.Join(kept, ", ") + ". A server's settings reference each as ${NAME}.", nil
	case "value":
		return c.value(cfg, args, given.Has("clear"))
	case "add":
		return c.add(ctx, cfg, call, args, given)
	case "install":
		return c.install(ctx, cfg, call, args, given)
	case "connect":
		return c.connect(cfg, args)
	case "tools":
		if len(args) == 0 {
			break
		}
		return c.tools(ctx, cfg, args[0], args[1:])
	case "serve":
		return c.serve(ctx, cfg, call, args)
	case "sign-out-all", "sign-in-all":
		if len(args) > 1 || verb == "sign-out-all" && len(args) > 0 {
			break
		}
		if verb == "sign-in-all" {
			return c.signInAll(ctx, cfg, args)
		}
		cleared, err := c.manager.Logout(cfg, "", true)
		switch {
		case err != nil && len(cleared) > 0:
			return "", fmt.Errorf("Signed out of %s. %w", strs.And(cleared), err)
		case err != nil:
			return "", err
		case len(cleared) == 0:
			return "No MCP server has a saved sign-in.", nil
		}
		return "Signed out of " + strs.And(cleared) + ". Sign in again with /mcp sign-in <server> when you need them.", nil
	case "sign-in":
		if len(args) < 1 || len(args) > 2 {
			break
		}
		flow, err := flowOf(args[0], args[1:])
		if err != nil {
			return "", err
		}
		if _, ok := c.status(cfg, args[0]); !ok {
			return "", fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", args[0])
		}
		return c.signIn(ctx, cfg, call, args[0], flow)
	case "show", "test", "on", "off", "sign-out", "remove":
		if len(args) != 1 {
			break
		}
		name := args[0]
		status, ok := c.status(cfg, name)
		if !ok {
			return "", fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
		}
		switch verb {
		case "show":
			return shownServer(status), nil
		case "test":
			return c.tested(ctx, cfg, status), nil
		case "on", "off":
			if err := c.manager.Enable(cfg, name, verb == "on"); err != nil {
				return "", err
			}
			return fmt.Sprintf("Turned %s %s. Open sessions get the change on their next message.", verb, name), nil
		case "remove":
			return c.remove(cfg, name, given.Has("purge"))
		}
		cleared, err := c.manager.Logout(cfg, name, false)
		switch {
		case err != nil:
			return "", err
		case len(cleared) == 0:
			return name + " has no saved sign-in.", nil
		}
		return "Signed out of " + name + ". Sign in again with /mcp sign-in " + name + " when you need it.", nil
	}
	return "", given.Wrong("/mcp has no " + strs.Typed(verb) + " with these words. Send /mcp help for what it does.")
}

// flowOf returns the sign-in flow a word after the server names: browser, code (or device), or the server's own when there is none.
func flowOf(name string, words []string) (string, error) {
	if len(words) == 0 {
		return "", nil
	}
	switch strings.ToLower(words[0]) {
	case "browser":
		return "browser", nil
	case "code", "device":
		return "device", nil
	}
	return "", fmt.Errorf("Sign in with browser or code, for example /mcp sign-in %s code.", name)
}

// signIn starts an OAuth sign-in to the named server and returns what the person does next: the address to open, or the address and the
// code to enter there. The sign-in goes on after this returns. The server connects once the person approves, and /mcp show reports the
// result. A server whose saved sign-in still works, or that fails at once, is reported right away. call is the slash call whose client
// is asked to open the address, nil when the text alone carries it.
func (c commands) signIn(ctx context.Context, cfg *config.Config, call *slash.Call, name, flow string) (string, error) {
	signin, err := c.manager.Login(cfg, name, flow, "")
	if err != nil {
		return "", err
	}
	link, code, err := signin.Prepared(ctx)
	if err != nil {
		return "", err
	}
	if link == "" {
		return "Signed in to " + name + ". It offers " + strs.Count(signin.Tools, "tool") + ".", nil
	}
	return opened(ctx, call, name, link, code, signin.Login.Note(), "icebath connects "+name+" once you approve. Send /mcp show "+name+
		" to check."), nil
}

// opened says how to finish a sign-in to name: open link, and enter code there for a sign-in with a code. It asks call's client to open
// the link when the client opens links (slash.ActionOpen): a link with a code works anywhere, and one without returns to a loopback
// address of the server, so only a client on the server's computer is asked. call is nil when the text alone carries the link.
func opened(ctx context.Context, call *slash.Call, name, link, code, note, then string) string {
	if call != nil {
		call.OpenLink(ctx, link, code == "")
	}
	if code != "" {
		return fmt.Sprintf("To sign in to %s, open %s and enter the code %s. %s", name, link, code, then)
	}
	text := fmt.Sprintf("To sign in to %s, open this address in a browser on the server's computer: %s", name, link)
	if note != "" {
		text += "\n" + note
	}
	return text + "\n" + then
}

// signInAll starts a sign-in to every server of the profile that is on and signs in with OAuth, and says what to do for each.
func (c commands) signInAll(ctx context.Context, cfg *config.Config, args []string) (string, error) {
	flow, err := flowOf("<server>", args)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, status := range c.manager.Status(cfg) {
		if !status.OAuth || !status.Enabled {
			continue
		}
		// A sign-in of every server gives one link each, and a call asks a client for one action, so the text alone carries them.
		said, err := c.signIn(ctx, cfg, nil, status.Name, flow)
		if err != nil {
			said = "Could not sign in to " + status.Name + ": " + strs.Full(err.Error())
		}
		lines = append(lines, said)
	}
	if len(lines) == 0 {
		return "No MCP server of this profile is on and signs in with OAuth.", nil
	}
	return strings.Join(lines, "\n\n"), nil
}

// add adds the server args name, run by the command and arguments after it, or reached at the address after it.
func (c commands) add(ctx context.Context, cfg *config.Config, call *slash.Call, args []string, given slash.Given) (string, error) {
	if len(args) < 2 {
		return "", given.Wrong("Give the new server a name, then the command that starts it or its address.")
	}
	adding := mcptools.Adding{Name: args[0], Token: given.Value("token"), Replace: given.Has("replace"),
		KeepWhenUnreachable: given.Has("keep"), Include: given.All("include")}
	if lower := strings.ToLower(args[1]); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if len(args) > 2 {
			return "", given.Wrong("An address takes nothing after it.")
		}
		adding.URL = args[1]
	} else {
		adding.Command, adding.Args = args[1], args[2:]
	}
	if given.Has("signin") {
		adding.Auth = "oauth"
	}
	if raw := given.Value("timeout"); raw != "" {
		seconds, err := strconv.ParseFloat(raw, 64)
		if err != nil || seconds <= 0 {
			return "", given.Wrong("--timeout takes a number of seconds, such as 30.")
		}
		adding.ConnectTimeout = time.Duration(seconds * float64(time.Second))
	}
	if env := given.All("env"); len(env) > 0 {
		adding.Env = map[string]string{}
		for _, pair := range env {
			key, value, ok := strings.Cut(pair, "=")
			if !ok || strings.TrimSpace(key) == "" {
				return "", given.Wrong("--env takes NAME=value, not " + strs.Typed(pair) + ".")
			}
			adding.Env[strings.TrimSpace(key)] = value
		}
	}
	return c.added(ctx, call, c.manager.Add(ctx, cfg, adding, nil))
}

// install installs the catalog entry args names, with the NAME=value pairs after it.
func (c commands) install(ctx context.Context, cfg *config.Config, call *slash.Call, args []string, given slash.Given) (string, error) {
	if len(args) == 0 {
		return "", given.Wrong("Name the catalog entry to install. Send /mcp catalog for the entries.")
	}
	adding := mcptools.Adding{Entry: args[0], Name: given.Value("name"), Replace: given.Has("replace"), Include: given.All("include"),
		Values: map[string]string{}}
	for _, pair := range args[1:] {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return "", given.Wrong("Give each value as NAME=value, not " + strs.Typed(pair) + ".")
		}
		adding.Values[strings.TrimSpace(key)] = value
	}
	return c.added(ctx, call, c.manager.Add(ctx, cfg, adding, nil))
}

// added says how an add from /mcp ended: added, waiting for the person's sign-in, or refused and why. A sign-in that waits asks call's
// client to open its link (opened).
func (c commands) added(ctx context.Context, call *slash.Call, out mcptools.Added) (string, error) {
	if out.Pending != nil {
		link, code, err := out.Pending.Prepared(ctx)
		if err != nil {
			return "", fmt.Errorf("Could not start the sign-in to %s, so it was not added. %s", out.Name, strs.Full(err.Error()))
		}
		then := out.Name + " is added once you approve. Send /mcp show " + out.Name + " to check."
		if link == "" {
			return "Signed in to " + out.Name + ". " + then, nil
		}
		return opened(ctx, call, out.Name, link, code, out.Pending.Login.Note(), then), nil
	}
	if !out.Added {
		lines := []string{out.Error}
		if len(out.Issues) > 0 {
			lines = append(lines, strings.Join(out.Issues, "\n"))
		}
		return "", fmt.Errorf("%s", strings.Join(lines, "\n"))
	}
	said := "Added " + out.Name + "."
	if out.Tools > 0 {
		said = "Added " + out.Name + ", which offers " + strs.Count(out.Tools, "tool") + "."
	}
	if !out.Enabled {
		said = "Saved " + out.Name + ", turned off."
	}
	lines := []string{said}
	if out.Notice != "" {
		lines = append(lines, out.Notice)
	}
	return strings.Join(append(lines, "Its tools reach new sessions, and open ones with /reload-mcp."), "\n"), nil
}

// remove removes the server name, and with purge the folder its install cloned.
func (c commands) remove(cfg *config.Config, name string, purge bool) (string, error) {
	var removed bool
	var err error
	if purge {
		removed, err = c.manager.Uninstall(cfg, name)
	} else {
		removed, err = c.manager.Remove(cfg, name)
	}
	switch {
	case err != nil:
		return "", err
	case !removed:
		return name + " comes with an extension, so only your changes to its settings were dropped. It goes with the extension.", nil
	}
	return "Removed " + name + ", its sign-in and its event subscriptions.", nil
}

// connect changes how the server args names is reached: by a command, an address, or an address it signs in to.
func (c commands) connect(cfg *config.Config, args []string) (string, error) {
	if len(args) < 3 {
		return "", fmt.Errorf("Usage: /mcp connect <server> (command <cmd> [args...] | address <url> | signin <url>)")
	}
	name, way := args[0], strings.ToLower(args[1])
	r := mcptools.Reconnecting{Way: way}
	switch way {
	case mcptools.ByCommand:
		r.Command, r.Args = args[2], args[3:]
	case mcptools.ByAddress, mcptools.BySignin:
		if len(args) > 3 {
			return "", fmt.Errorf("An address takes nothing after it.")
		}
		r.URL = args[2]
	}
	issues, err := c.manager.Reconnect(cfg, name, r)
	switch {
	case err != nil:
		return "", err
	case len(issues) > 0:
		return "", fmt.Errorf("%s was not changed, because its settings failed the check.\n%s", name, strings.Join(issues, "\n"))
	case way == mcptools.ByCommand:
		return name + " now runs as a command on the server's computer.", nil
	case way == mcptools.BySignin:
		return name + " is now reached at " + mcp.Redact(r.URL) + ", and signs in with OAuth. Sign in with /mcp sign-in " + name + ".", nil
	}
	return name + " is now reached at " + mcp.Redact(r.URL) + ".", nil
}

// value says whether the value args names is set, or sets it to the word after the name, or clears it.
func (c commands) value(cfg *config.Config, args []string, clear bool) (string, error) {
	switch {
	case len(args) == 0 || len(args) > 2 || clear && len(args) > 1:
		return "", fmt.Errorf("Usage: /mcp value <NAME> [<value> | --clear]")
	case clear:
		if err := c.manager.SetValue(cfg, args[0], ""); err != nil {
			return "", err
		}
		return "Cleared " + args[0] + ".", nil
	case len(args) == 2:
		if err := c.manager.SetValue(cfg, args[0], args[1]); err != nil {
			return "", err
		}
		return "Saved " + args[0] + ". A server's settings reference it as ${" + args[0] + "}.", nil
	case c.manager.Value(cfg, args[0]) != "":
		return args[0] + " is set.", nil
	}
	return args[0] + " is not set. Save it with /mcp value " + args[0] + " <value>.", nil
}

// tools lists the tools of the server name and which are on, or turns tools on and off: after "on" the names that follow are turned on,
// after "off" turned off.
func (c commands) tools(ctx context.Context, cfg *config.Config, name string, words []string) (string, error) {
	var listed []mcptools.Summary
	var err error
	if len(words) == 0 {
		listed, err = c.manager.ToolsOf(ctx, cfg, name)
	} else {
		asked, on := map[string]bool{}, true
		for i, word := range words {
			switch strings.ToLower(word) {
			case "on":
				on = true
			case "off":
				on = false
			default:
				if i == 0 {
					return "", fmt.Errorf("Say on or off before the tools, for example /mcp tools %s off %s.", name, word)
				}
				asked[word] = on
			}
		}
		if len(asked) == 0 {
			return "", fmt.Errorf("Name the tools to turn on or off, for example /mcp tools %s off <tool>.", name)
		}
		listed, err = c.manager.SetTools(ctx, cfg, name, asked)
	}
	if err != nil {
		return "", err
	}
	on := 0
	for _, tool := range listed {
		if tool.On {
			on++
		}
	}
	lines := []string{fmt.Sprintf("%d of %s of %s are on for new sessions.", on, strs.Count(len(listed), "tool"), name), ""}
	for i, tool := range listed {
		if i == testedShown*5 {
			lines = append(lines, "  and "+strs.Count(len(listed)-i, "more tool")+".")
			break
		}
		state := "off"
		if tool.On {
			state = "on"
		}
		lines = append(lines, "  "+state+"  "+tool.Name)
	}
	return strings.Join(append(lines, "", "Turn tools on or off with /mcp tools "+name+" on|off <tool>..."), "\n"), nil
}

// serve says how another program reaches the MCP endpoint of cfg's profile, after turning it on or off when args says so.
func (c commands) serve(ctx context.Context, cfg *config.Config, call *slash.Call, args []string) (string, error) {
	if len(args) > 1 {
		return "", fmt.Errorf("Usage: /mcp serve [on | off]")
	}
	told := ""
	if len(args) == 1 {
		on := strings.ToLower(args[0])
		if on != "on" && on != "off" {
			return "", fmt.Errorf("Usage: /mcp serve [on | off]")
		}
		if err := cfg.In(cfg.Profile()).Set(mcpconfig.ServeEnabled, on == "on"); err != nil {
			return "", err
		}
		told = "Turned " + on + " the MCP endpoint of profile " + cfg.Profile() + ".\n\n"
	}
	withheld := ""
	if fromChat(call) {
		withheld = "The API key is not sent into a chat. Send /mcp serve from your icebath client, or read API_SERVER_KEY in the " +
			"profile's .env file."
	}
	endpoint := c.verbs.Endpoint(ctx, cfg, withheld)
	state := "off"
	if endpoint.GetEnabled() {
		state = "on"
	}
	lines := []string{"**MCP endpoint of profile " + cfg.Profile() + "**: " + state + "."}
	if endpoint.GetLocalUrl() != "" {
		lines = append(lines, "- On the server's computer: "+endpoint.GetLocalUrl())
	}
	if endpoint.GetUrl() != "" {
		lines = append(lines, "- From another computer: "+endpoint.GetUrl())
	} else if endpoint.GetProblem() != "" {
		lines = append(lines, "- From another computer: none. "+endpoint.GetProblem())
	}
	if endpoint.GetKey() != "" {
		lines = append(lines, "- Key, sent as Authorization: Bearer <key>: "+endpoint.GetKey())
	} else {
		lines = append(lines, "- Key: "+endpoint.GetWithheld())
	}
	gets := "the chat app tools"
	if endpoint.GetTools() {
		gets = "the chat app tools and the agent's tools"
		if endpoint.GetAcceptHooks() {
			gets += ", running hooks without asking"
		}
	}
	lines = append(lines, "- A session gets "+gets+". A client asks otherwise with tools=1 or 0 and accept_hooks=1 or 0 in the address, "+
		"and directory=<folder> sets where the agent's tools work.")
	if n := endpoint.GetSessions(); n > 0 {
		lines = append(lines, "- "+strs.Count(int(n), "MCP session")+" open.")
	}
	if endpoint.GetEnabled() {
		lines = append(lines, "", "Turn it off with /mcp serve off.")
	} else {
		lines = append(lines, "", "Turn it on with /mcp serve on.")
	}
	return told + strings.Join(lines, "\n"), nil
}

// catalog lists the catalog entries the profile can install, with what each needs, and those it cannot with why.
func (c commands) catalog(cfg *config.Config) string {
	holding := c.manager.Holding(cfg)
	var lines, later []string
	for _, entry := range c.manager.Catalog(cfg) {
		if entry.Problem != "" {
			later = append(later, fmt.Sprintf("%s: %s", entry.Name, strs.Full(entry.Problem)))
			continue
		}
		line := entry.Name
		if about := strs.Line(entry.Description); about != "" {
			line += ": " + strs.Head(about, 100)
		}
		if holding.Stored(entry.Name) != nil {
			line += " (installed)"
		} else if missing := holding.Missing(entry); len(missing) > 0 {
			var names []string
			for _, spec := range missing {
				if spec.Required {
					names = append(names, spec.Name)
				}
			}
			if len(names) > 0 {
				line += " (needs " + strs.And(names) + ")"
			}
		}
		lines = append(lines, "  "+line)
	}
	if len(lines) == 0 && len(later) == 0 {
		return "The catalog is empty."
	}
	out := append([]string{strs.Count(len(lines), "catalog entry") + ":", ""}, lines...)
	if len(later) > 0 {
		out = append(out, "", "Not installable now:")
		for _, line := range later {
			out = append(out, "  "+line)
		}
	}
	return strings.Join(append(out, "", "Install one with /mcp install <entry> [NAME=value...]."), "\n")
}

// status returns the status of the named server.
func (c commands) status(cfg *config.Config, name string) (mcptools.Status, bool) {
	statuses := c.manager.Status(cfg)
	at := slices.IndexFunc(statuses, func(status mcptools.Status) bool { return status.Name == name })
	if at < 0 {
		return mcptools.Status{}, false
	}
	return statuses[at], true
}

// listed reports every configured server with its state, tool count, what it runs or contacts, and its tool filter.
func (c commands) listed(cfg *config.Config) string {
	statuses := c.manager.Status(cfg)
	if len(statuses) == 0 {
		return "No MCP servers are configured. Add one with /mcp add, or install a catalog entry with /mcp install <entry>."
	}
	lines := []string{strs.Count(len(statuses), "MCP server") + ":", ""}
	for _, status := range statuses {
		state := status.Words()
		if status.Tools > 0 {
			state += ", " + strs.Count(status.Tools, "tool")
		}
		lines = append(lines, fmt.Sprintf("%s (%s): %s. %s", status.Name, status.Transport, state, filterLine(status.Raw)))
		if target := targetOf(status.Raw); target != "" {
			lines = append(lines, "  "+target)
		}
	}
	return strings.Join(append(lines, "", "Show one with /mcp show <server>, test it with /mcp test <server>, or send /mcp help for the rest."),
		"\n")
}

// shownServer describes one server: what it runs or contacts, its state, sign-in, tool filter and missing values.
func shownServer(status mcptools.Status) string {
	lines := []string{"MCP server " + status.Name + ":", "", "Transport: " + status.Transport}
	if target := targetOf(status.Raw); target != "" {
		lines = append(lines, "Target: "+target)
	}
	enabled := "on"
	if !status.Enabled {
		enabled = "off"
	}
	lines = append(lines, "Turned "+enabled+".", "State: "+status.Words()+".")
	if status.Tools > 0 {
		lines = append(lines, "Tools: "+strs.Count(status.Tools, "tool")+". Choose them with /mcp tools "+status.Name+".")
	}
	if status.Extension != "" {
		lines = append(lines, "Provided by the extension "+status.Extension+".")
	}
	switch {
	case status.NeedsAuth:
		lines = append(lines, "Sign-in: the server refused the saved sign-in, or needs one. Sign in with /mcp sign-in "+status.Name+".")
	case status.OAuth && status.SignedIn:
		lines = append(lines, "Sign-in: signed in with OAuth.")
	case status.OAuth:
		lines = append(lines, "Sign-in: not signed in. Sign in with /mcp sign-in "+status.Name+".")
	}
	lines = append(lines, "Tool filter: "+filterLine(status.Raw))
	if len(status.Missing) > 0 {
		lines = append(lines, "Missing values: "+strings.Join(status.Missing, ", ")+". Set each with /mcp value <NAME> <value>.")
	}
	if status.Error != "" {
		lines = append(lines, "Last error: "+strs.Full(status.Error))
	}
	return strings.Join(lines, "\n")
}

// tested connects to the server once and lists the tools it offers, or says why it could not connect and what to do.
func (c commands) tested(ctx context.Context, cfg *config.Config, status mcptools.Status) string {
	probe, err := c.manager.Probe(ctx, cfg, status.Name, status.Raw, 0, nil)
	if err != nil {
		return "Could not connect to " + status.Name + ": " + strs.Full(err.Error()) + "\n\n" + mcptools.NextStep(status.Name, err)
	}
	lines := []string{fmt.Sprintf("Connected to %s: %s.", status.Name, strs.Count(len(probe.Tools), "tool"))}
	if status.OAuth && !c.manager.SignedIn(cfg, status.Name) {
		lines = append(lines, "It answered without a sign-in, but it uses OAuth, so its tool calls need one. Sign in with /mcp sign-in "+
			status.Name+".")
	}
	if len(probe.Tools) > 0 {
		lines = append(lines, "")
	}
	for i, tool := range probe.Tools {
		if i == testedShown {
			lines = append(lines, "  and "+strs.Count(len(probe.Tools)-testedShown, "more tool")+".")
			break
		}
		line := "  " + tool.Name
		if about := strs.Line(tool.Description); about != "" {
			line += ": " + strs.Head(about, 100)
		}
		lines = append(lines, line)
	}
	if probe.Prompts != nil || probe.Resources != nil {
		lines = append(lines, "", fmt.Sprintf("Prompts: %d. Resources: %d.", deref(probe.Prompts), deref(probe.Resources)))
	}
	return strings.Join(lines, "\n")
}

// deref returns the value n points to, or 0 when it is nil.
func deref(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// targetOf returns what a server contacts or runs, with secrets masked.
func targetOf(raw map[string]any) string {
	if link, ok := raw["url"].(string); ok && link != "" {
		return mcp.Redact(link)
	}
	command, _ := raw["command"].(string)
	if command == "" {
		return ""
	}
	return mcp.Redact(strings.Join(append([]string{command}, mcptools.Args(raw["args"])...), " "))
}

// filterLine describes a server's tool filter.
func filterLine(raw map[string]any) string {
	filter, _ := raw["tools"].(map[string]any)
	switch include := filter["include"].(type) {
	case string:
		return "Only " + include + "."
	case []any:
		if len(include) == 0 {
			return "Only listed tools, and none are listed."
		}
		return "Only " + joined(include) + "."
	}
	exclude, _ := filter["exclude"].([]any)
	if len(exclude) == 0 {
		return "All tools offered."
	}
	return "All tools except " + joined(exclude) + "."
}

// joined lists the items of a configured list, separated by commas.
func joined(items []any) string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = fmt.Sprint(item)
	}
	return strings.Join(names, ", ")
}
