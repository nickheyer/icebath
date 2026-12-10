package slash

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage lists supported /debug subcommands.
const usage = "[share | local | pending | delete <address>...]"

// app identifies the terminal app platform where /debug local is supported.
const app = "tui"

type commands struct {
	debug *debug.Debug

	mu sync.Mutex
	// Latest collected report token per session ID for /debug share.
	made map[string]string
}

func Register(registry *slash.Slash, dg *debug.Debug) {
	registry.Register(&commands{debug: dg, made: map[string]string{}})
}

func (c *commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "debug", Usage: usage, Help: "Share a diagnostic report with secrets masked", Run: c.run},
	}
}

// run handles /debug subcommands: preview/collect, share, local, pending, and delete.
func (c *commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) || len(words) == 1 && slash.Helping(words[0].Text) {
		return "Usage: /debug " + usage, nil
	}
	given, err := slash.Parse("debug", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := strings.ToLower(strs.First(given.Words))
	if verb != "delete" && len(given.Words) > 1 {
		return slash.Answered("", given.Wrong("/debug "+verb+" does not accept more arguments."))
	}
	switch verb {
	case "":
		return c.collect(ctx, call), nil
	case "share":
		return c.share(ctx, call)
	case "local":
		if call.Platform != app {
			return "/debug local is only available in the terminal app. Use /debug to see what would be shared.", nil
		}
		bundle := c.debug.Collect(ctx, call.Config, 0, true)
		return "```\n" + bundle.Parts[0].Text + "```", nil
	case "pending":
		return c.pending(), nil
	case "delete":
		if len(given.Words) < 2 {
			return slash.Answered("", given.Wrong("Provide the URLs to delete."))
		}
		var lines []string
		for _, deleted := range c.debug.Delete(ctx, call.Config, given.Words[1:]) {
			mark := "✗"
			if deleted.Done {
				mark = "✓"
			}
			lines = append(lines, mark+" "+deleted.Address+": "+deleted.Said)
		}
		return strings.Join(lines, "\n"), nil
	}
	return slash.Answered("", given.Wrong("Use /debug share, local, pending or delete."))
}

// collect builds and caches a debug report for the session and summarizes its contents and destination.
func (c *commands) collect(ctx context.Context, call *slash.Call) string {
	bundle := c.debug.Collect(ctx, call.Config, 0, true)
	c.mu.Lock()
	c.made[call.SessionID] = bundle.Token
	c.mu.Unlock()
	report := bundle.Parts[0].Text
	said := fmt.Sprintf("**Debug report**\n"+
		"\n"+
		"%s\n"+
		"\n"+
		"Includes setup details and recent logs: %s in %s. Use /debug share within 15 minutes to upload this report.", c.debug.Notice(), strs.Size(float64(len(report))),
		strs.Count(strings.Count(report, "\n"), "line"))
	if call.Platform == app {
		said += " Preview it with /debug local."
	}
	return said
}

// share uploads the last report prepared by /debug in the current session.
func (c *commands) share(ctx context.Context, call *slash.Call) (string, error) {
	c.mu.Lock()
	token, ok := c.made[call.SessionID]
	delete(c.made, call.SessionID)
	c.mu.Unlock()
	if !ok {
		return "Run /debug to prepare a report and see its contents and destination. Then use /debug share to upload it.", nil
	}
	shared, err := c.debug.Share(ctx, call.Config, token)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString("**Debug report shared**\n\n")
	for _, link := range shared.Links {
		fmt.Fprintf(&out, "- %s: %s, %s\n", link.Title, link.Address, until(link))
	}
	for _, failure := range shared.Failures {
		fmt.Fprintf(&out, "- Not shared: %s\n", failure)
	}
	out.WriteString("\n" +
		"Share these links with support. To delete a paste early, use /debug delete <URL>.")
	return out.String(), nil
}

// pending formats the list of shared pastes scheduled for deletion.
func (c *commands) pending() string {
	links := c.debug.Pending()
	if len(links) == 0 {
		return "No shared reports are pending deletion."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "**%s online**\n\n", strs.Count(len(links), "paste"))
	for _, link := range links {
		fmt.Fprintf(&out, "- %s: %s, %s\n", link.Title, link.Address, until(link))
	}
	return out.String()
}

// until formats a paste's service and retention status.
func until(link debug.Link) string {
	switch {
	case link.Until.IsZero():
		return "on " + link.Service + " permanently"
	case link.Deletes:
		return "on " + link.Service + ", deleted at " + link.Until.Local().Format(time.DateTime)
	}
	return "on " + link.Service + " until " + link.Until.Local().Format(time.DateTime) + " (cannot be deleted early)"
}
