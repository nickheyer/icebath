package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcptools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Usage syntax for /mcp-servers.
const serversUsage = "[list | show <server> | test <server> | on <server> | off <server> | sign-in <server> [browser | code] | " +
	"sign-out <server> | sign-out-all]"

// Most tools a /mcp-servers test lists by name before summing up the rest.
const testedShown = 20

// /mcp-servers verbs that change what the profile runs or signs in with.
var changes = map[string]bool{"on": true, "off": true, "sign-in": true, "sign-out": true, "sign-out-all": true}

// servers lists the profile's MCP servers, shows or tests one, turns one on or off, signs in to one, or clears saved sign-ins.
func (c commands) servers(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	words := strings.Fields(call.Argument)
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0])
	}
	// A chat app may list, show and test servers, but only the person at this computer turns servers on or off or clears a saved
	// sign-in, the same floor every other sign-in and credential command keeps.
	if changes[verb] && (call.Commands != nil || !access.Local(call.Platform)) {
		return "", fmt.Errorf("/mcp-servers %s changes this profile's servers or sign-ins, so it runs only in icebath on this computer. Run "+
			"it there instead.", verb)
	}
	switch verb {
	case "", "list":
		if len(words) > 1 {
			break
		}
		return c.listed(cfg), nil
	case "sign-out-all":
		if len(words) > 1 {
			break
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
		return "Signed out of " + strs.And(cleared) + ". Sign in again in /mcp when you need them.", nil
	case "sign-in":
		if len(words) < 2 || len(words) > 3 {
			break
		}
		flow := ""
		if len(words) == 3 {
			switch strings.ToLower(words[2]) {
			case "browser":
				flow = "browser"
			case "code", "device":
				flow = "device"
			default:
				return "", fmt.Errorf("Sign in with browser or code, for example /mcp-servers sign-in %s code.", words[1])
			}
		}
		if _, ok := c.status(cfg, words[1]); !ok {
			return "", fmt.Errorf("No MCP server named %q exists. Run /mcp-servers to list your servers.", words[1])
		}
		return c.signIn(ctx, cfg, words[1], flow)
	case "show", "test", "on", "off", "sign-out":
		if len(words) != 2 {
			break
		}
		name := words[1]
		status, ok := c.status(cfg, name)
		if !ok {
			return "", fmt.Errorf("No MCP server named %q exists. Run /mcp-servers to list your servers.", name)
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
		}
		cleared, err := c.manager.Logout(cfg, name, false)
		switch {
		case err != nil:
			return "", err
		case len(cleared) == 0:
			return name + " has no saved sign-in.", nil
		}
		return "Signed out of " + name + ". Sign in again in /mcp when you need it.", nil
	}
	return "", fmt.Errorf("Usage: /mcp-servers %s", serversUsage)
}

const prepareWait = 30 * time.Second

// signIn starts an OAuth sign-in to the named server and returns what the person does next: the address to open, or the address and the
// code to enter there. The sign-in goes on after this returns; the server connects once the person approves, and /mcp-servers show
// reports the result. A server whose saved sign-in still works, or that fails at once, is reported right away.
func (c commands) signIn(ctx context.Context, cfg *config.Config, name, flow string) (string, error) {
	signin, err := c.manager.Login(cfg, name, flow, "")
	if err != nil {
		return "", err
	}
	linkCtx, cancelLink := context.WithTimeout(ctx, prepareWait)
	stopLink := make(chan struct{})
	go func() {
		select {
		case <-signin.Done:
			cancelLink()
		case <-linkCtx.Done():
		case <-stopLink:
		}
	}()
	link, code, err := signin.Login.Link(linkCtx)
	close(stopLink)
	cancelLink()
	if err != nil {
		select {
		case <-signin.Done:
		default:
			if ctx.Err() != nil {
				signin.Cancel(errors.New("Sign-in canceled."))
				return "", ctx.Err()
			}
			late := fmt.Sprintf("The sign-in link did not appear within %s.", strs.Span(prepareWait))
			signin.Cancel(errors.New(late))
			return "", errors.New(late)
		}
		if signin.Err != nil {
			return "", errors.New(signin.Reason())
		}
		return "Signed in to " + name + ". It offers " + strs.Count(signin.Tools, "tool") + ".", nil
	}
	check := "icebath connects " + name + " once you approve. Run /mcp-servers show " + name + " to check."
	if code != "" {
		return fmt.Sprintf("To sign in to %s, open %s and enter the code %s. %s", name, link, code, check), nil
	}
	text := fmt.Sprintf("To sign in to %s, open this address in a browser on the computer running icebath: %s", name, link)
	if note := signin.Login.Note(); note != "" {
		text += "\n" + note
	}
	return text + "\n" + check, nil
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
		return "No MCP servers are configured. Add one in /mcp."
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
	return strings.Join(append(lines, "", "Show one with /mcp-servers show <server>, or test it with /mcp-servers test <server>."), "\n")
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
		lines = append(lines, "Tools: "+strs.Count(status.Tools, "tool")+".")
	}
	if status.Extension != "" {
		lines = append(lines, "Provided by the extension "+status.Extension+".")
	}
	switch {
	case status.NeedsAuth:
		lines = append(lines, "Sign-in: the server refused the saved sign-in, or needs one. Sign in with /mcp-servers sign-in "+status.Name+
			" or in /mcp.")
	case status.OAuth && status.SignedIn:
		lines = append(lines, "Sign-in: signed in with OAuth.")
	case status.OAuth:
		lines = append(lines, "Sign-in: not signed in. Sign in with /mcp-servers sign-in "+status.Name+" or in /mcp.")
	}
	lines = append(lines, "Tool filter: "+filterLine(status.Raw))
	if len(status.Missing) > 0 {
		lines = append(lines, "Missing values: "+strings.Join(status.Missing, ", ")+". Set them in /mcp.")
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
		lines = append(lines, "It answered without a sign-in, but it uses OAuth, so its tool calls need one. Sign in to "+status.Name+" in /mcp.")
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
