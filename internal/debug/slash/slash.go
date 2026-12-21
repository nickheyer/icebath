package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage lists supported /debug subcommands.
const usage = "[full | share | local | pending | delete <address>...]"

// here reports whether call comes from the terminal app or an interactive shell session, where /debug local shows the report locally
// instead of posting it into a chat.
func here(call *slash.Call) bool {
	return surface.IsOwn(call.Platform)
}

// shared reports whether the full report holds the shared logs, crash reports and update log, which hold the records of every profile:
// only for one of icebath's own clients or the command line on a connection that reaches every profile (debug.SharedLogs). A chat gets
// the logs inside its profile's folder alone, as /logs gives it.
func shared(ctx context.Context, call *slash.Call) bool {
	return here(call) && debug.SharedLogs(ctx)
}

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
		{Name: "debug", UiAction: slash.OpenView("debug"), Usage: usage, Help: "Share a diagnostic summary, or the full report with secrets masked", Run: c.run},
	}
}

// run handles /debug subcommands: prepare the summary or the full report, share, local, pending, and delete. Nothing leaves this
// computer until /debug share follows the preview of what it uploads.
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
		return c.summary(ctx, call), nil
	case "full":
		return c.collect(ctx, call), nil
	case "share":
		return c.share(ctx, call)
	case "local":
		// A chat cannot keep the report on this computer, so local never falls through to an upload there.
		if !here(call) {
			return "/debug local works only in the terminal app, where the report stays on this computer. Nothing was uploaded. " +
				"Use /debug to prepare the allowlisted summary, then /debug share to upload it.", nil
		}
		bundle := c.debug.Collect(ctx, call.Config, 0, true, shared(ctx, call))
		return "```\n" + bundle.Parts[0].Text + "```", nil
	case "pending":
		// Expired pastes are deleted first, so the list shows only what is still online.
		c.debug.Sweep(ctx)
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
	return slash.Answered("", given.Wrong("Use /debug full, share, local, pending or delete."))
}

// summary builds and caches the allowlisted public summary for the session and shows it with its destination.
func (c *commands) summary(ctx context.Context, call *slash.Call) string {
	bundle := c.debug.Summarize(ctx, call.Config, 0)
	c.mu.Lock()
	c.made[call.SessionID] = bundle.Token
	c.mu.Unlock()
	said := "**Debug summary**\n\n" + c.debug.Notice(false) + "\n\n```\n" + bundle.Parts[0].Text + "```\n\n" +
		"Nothing was uploaded. Use /debug share within 15 minutes to upload this summary, or /debug full to prepare the full report " +
		"with logs instead."
	if here(call) {
		said += " Use /debug local to view the full report without uploading anything."
	}
	return said
}

// collect builds and caches the full masked report with its full-log attachments for the session and summarizes its contents and
// destination.
func (c *commands) collect(ctx context.Context, call *slash.Call) string {
	bundle := c.debug.Collect(ctx, call.Config, 0, false, shared(ctx, call))
	c.mu.Lock()
	c.made[call.SessionID] = bundle.Token
	c.mu.Unlock()
	report := bundle.Parts[0].Text
	var attached []string
	for _, part := range bundle.Parts[1:] {
		attached = append(attached, part.Title)
	}
	with := ""
	if len(attached) > 0 {
		with = " Each full log is uploaded as its own paste: " + strings.Join(attached, ", ") + "."
	}
	said := fmt.Sprintf("**Debug report**\n"+
		"\n"+
		"%s\n"+
		"\n"+
		"Includes setup details and recent logs: %s in %s.%s Nothing was uploaded. Use /debug share within 15 minutes to upload this "+
		"report.", c.debug.Notice(true), strs.Size(float64(len(report))), strs.Count(strings.Count(report, "\n"), "line"), with)
	if here(call) {
		said += " Preview it with /debug local."
	}
	return said
}

// share uploads the last report prepared by /debug in the current session.
func (c *commands) share(ctx context.Context, call *slash.Call) (string, error) {
	c.mu.Lock()
	token, ok := c.made[call.SessionID]
	c.mu.Unlock()
	if !ok {
		return "Nothing was uploaded. Run /debug to prepare the summary, or /debug full for the full report, and see its contents " +
			"and destination. Then use /debug share to upload it.", nil
	}
	shared, err := c.debug.Share(ctx, call.Config, token)
	if err != nil {
		if errors.Is(err, debug.ErrExpired) {
			c.mu.Lock()
			if c.made[call.SessionID] == token {
				delete(c.made, call.SessionID)
			}
			c.mu.Unlock()
		}
		if here(call) {
			return "", fmt.Errorf("%w Use /debug local to view the report on this computer without uploading it.", err)
		}
		return "", err
	}
	c.mu.Lock()
	if c.made[call.SessionID] == token {
		delete(c.made, call.SessionID)
	}
	c.mu.Unlock()
	var out strings.Builder
	if shared.Full {
		out.WriteString("**Debug report shared**\n\n")
	} else {
		out.WriteString("**Debug summary shared**\n\n")
	}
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
