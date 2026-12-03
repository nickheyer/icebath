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

// Words /debug takes
const usage = "[share | local | pending | delete <address>…]"

// Session source of the terminal app, the one place the report is shown whole
const app = "tui"

type commands struct {
	debug *debug.Debug

	mu sync.Mutex
	// Token of the report /debug made last in each session, by the session, which /debug share uploads
	made map[string]string
}

func Register(registry *slash.Slash, dg *debug.Debug) {
	registry.Register(&commands{debug: dg, made: map[string]string{}})
}

func (c *commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "debug", Usage: usage, Help: "Share a report of this install to ask for help, its secrets masked", Run: c.run},
	}
}

// /debug says what a report would hold and where it would go, /debug share uploads exactly that, /debug local shows it in the terminal app,
// /debug pending lists the pastes kept to be deleted and /debug delete deletes pastes by their addresses. A chat app shares the report alone,
// the logs shared whole staying for the Debug report screen of the terminal app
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
		return slash.Answered("", given.Wrong("/debug "+verb+" takes no more words."))
	}
	switch verb {
	case "":
		return c.collect(ctx, call), nil
	case "share":
		return c.share(ctx, call)
	case "local":
		if call.Platform != app {
			return "/debug local shows the report on the computer icebath runs on, so it isn't shown outside the terminal app. Send /debug to see what " +
				"would be shared from here.", nil
		}
		bundle := c.debug.Collect(ctx, call.Config, 0, true)
		return "```\n" + bundle.Parts[0].Text + "```", nil
	case "pending":
		return c.pending(), nil
	case "delete":
		if len(given.Words) < 2 {
			return slash.Answered("", given.Wrong("Name the address of each paste to delete."))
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
	return slash.Answered("", given.Wrong("/debug takes share, local, pending or delete."))
}

// Makes the report the session would share and says what it holds and where it would go, kept for /debug share
func (c *commands) collect(ctx context.Context, call *slash.Call) string {
	bundle := c.debug.Collect(ctx, call.Config, 0, true)
	c.mu.Lock()
	c.made[call.SessionID] = bundle.Token
	c.mu.Unlock()
	report := bundle.Parts[0].Text
	said := fmt.Sprintf("**Debug report**\n\n%s\n\nThe report holds the setup summary of this install and the end of its logs, %s in %s. "+
		"Send /debug share within 15 minutes to upload exactly this.", c.debug.Notice(), strs.Size(float64(len(report))),
		strs.Count(strings.Count(report, "\n"), "line"))
	if call.Platform == app {
		said += " /debug local shows it here first."
	}
	return said
}

// Uploads the report /debug made last in the session and gives its links
func (c *commands) share(ctx context.Context, call *slash.Call) (string, error) {
	c.mu.Lock()
	token, ok := c.made[call.SessionID]
	delete(c.made, call.SessionID)
	c.mu.Unlock()
	if !ok {
		return "Send /debug first: it says what the report holds and where it goes, and /debug share then uploads exactly that.", nil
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
	out.WriteString("\nShare these links with whoever helps you. /debug delete and the address deletes a paste sooner.")
	return out.String(), nil
}

// The pastes kept to be deleted, the first due first
func (c *commands) pending() string {
	links := c.debug.Pending()
	if len(links) == 0 {
		return "No shared report is kept online to be deleted."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "**%s kept online**\n\n", strs.Count(len(links), "paste"))
	for _, link := range links {
		fmt.Fprintf(&out, "- %s: %s, %s\n", link.Title, link.Address, until(link))
	}
	return out.String()
}

// What becomes of the paste and when, in words
func until(link debug.Link) string {
	switch {
	case link.Until.IsZero():
		return "on " + link.Service + " for good"
	case link.Deletes:
		return "on " + link.Service + ", deleted at " + link.Until.Local().Format(time.DateTime)
	}
	return "on " + link.Service + " until " + link.Until.Local().Format(time.DateTime) + ", which can't be deleted sooner"
}
