package slash

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is the syntax of /debug.
const usage = "[@profile] [full] [lines] | local [lines] | share | pending | delete <address>..."

// here reports whether call comes from one of icebath's own clients, where /debug local shows the report to the caller instead of
// posting it into a chat.
func here(call *slash.Call) bool {
	return surface.IsOwn(call.Platform)
}

// shared reports whether the full report holds the shared logs, crash reports and update log, which hold the records of every profile:
// only for one of icebath's own clients on a connection that reaches every profile (debug.SharedLogs). A chat gets the logs inside its
// profile's folder alone, as /logs gives it.
func shared(ctx context.Context, call *slash.Call) bool {
	return here(call) && debug.SharedLogs(ctx)
}

// prepared is the report /debug prepared in a session: its share token and the configuration of the profile it is about, whose paste
// settings /debug share uses.
type prepared struct {
	token string
	cfg   *config.Config
}

type commands struct {
	debug *debug.Debug

	mu sync.Mutex
	// Latest report prepared per session ID for /debug share.
	made map[string]prepared
}

func Register(registry *slash.Slash, dg *debug.Debug) {
	registry.Register(&commands{debug: dg, made: map[string]prepared{}})
}

func (c *commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "debug", UiAction: slash.OpenView("debug"), Usage: usage, Help: "Share a diagnostic summary, or the full report with secrets masked", Run: c.run},
	}
}

// run handles the /debug verbs: prepare the summary or the full report, share, local, pending (or pastes), and delete, each for the
// profile an "@profile" prefix names when the connection reaches it. Nothing leaves this computer until /debug share follows the
// preview of what it uploads.
func (c *commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, argument := call.Config, call.Argument
	if named, rest := profile.Split(argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, argument = reached, rest
	}
	words, err := strs.Chat(argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) || len(words) == 1 && slash.Helping(words[0].Text) {
		return "Usage: /debug " + usage, nil
	}
	given, err := slash.Parse("debug", "", usage, slash.Options{}, argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := strings.ToLower(strs.First(given.Words))
	switch verb {
	case "share", "pending", "pastes":
		if len(given.Words) > 1 {
			return slash.Answered("", given.Wrong("/debug "+verb+" does not accept more arguments."))
		}
	}
	switch verb {
	case "share":
		return c.share(ctx, call)
	case "pending", "pastes":
		// Expired pastes are deleted first, so the list shows only what is still online.
		c.debug.Sweep(ctx)
		return c.pending(), nil
	case "delete":
		if len(given.Words) < 2 {
			return slash.Answered("", given.Wrong("Provide the URLs to delete."))
		}
		var lines []string
		for _, deleted := range c.debug.Delete(ctx, cfg, given.Words[1:]) {
			mark := "✗"
			if deleted.Done {
				mark = "✓"
			}
			lines = append(lines, mark+" "+deleted.Address+": "+deleted.Said)
		}
		return strings.Join(lines, "\n"), nil
	}
	full, local, lines, err := reporting(given.Words)
	if err != nil {
		return slash.Answered("", given.Wrong(err.Error()))
	}
	switch {
	case local:
		// A chat cannot keep the report on this computer, so local never falls through to an upload there.
		if !here(call) {
			return "/debug local works only in one of icebath's own clients, which shows the report without posting it to a chat. " +
				"Nothing was uploaded. Use /debug to prepare the allowlisted summary, then /debug share to upload it.", nil
		}
		bundle := c.debug.Collect(ctx, cfg, lines, true, shared(ctx, call))
		return "```\n" + bundle.Parts[0].Text + "```", nil
	case full:
		return c.collect(ctx, call, cfg, lines), nil
	}
	return c.summary(ctx, call, cfg, lines), nil
}

// reporting parses the words of a /debug that prepares or shows a report: full, local (first, and never with full), and a positive
// count of log lines, each at most once.
func reporting(words []string) (full, local bool, lines int, err error) {
	for i, word := range words {
		switch lower := strings.ToLower(word); {
		case lower == "full" && !full && !local:
			full = true
		case lower == "local" && i == 0:
			local = true
		default:
			n, convErr := strconv.Atoi(word)
			if convErr != nil || n < 1 || lines != 0 {
				return false, false, 0, errors.New("Use /debug [full] [lines], local [lines], share, pending or delete <address>, where " +
					"lines is a positive count of log lines.")
			}
			lines = min(n, debugconfig.LinesMost)
		}
	}
	return full, local, lines, nil
}

// keep records the report prepared for the session of call, about cfg's profile.
func (c *commands) keep(call *slash.Call, token string, cfg *config.Config) {
	c.mu.Lock()
	c.made[call.SessionID] = prepared{token: token, cfg: cfg}
	c.mu.Unlock()
}

// forget drops the report prepared for the session of call when it is still the one with token.
func (c *commands) forget(call *slash.Call, token string) {
	c.mu.Lock()
	if c.made[call.SessionID].token == token {
		delete(c.made, call.SessionID)
	}
	c.mu.Unlock()
}

// summary builds and keeps the allowlisted public summary of cfg's profile for the session and shows it with its destination.
func (c *commands) summary(ctx context.Context, call *slash.Call, cfg *config.Config, lines int) string {
	bundle := c.debug.Summarize(ctx, cfg, lines)
	c.keep(call, bundle.Token, cfg)
	said := "**Debug summary**\n\n" + c.debug.Notice(false) + "\n\n```\n" + bundle.Parts[0].Text + "```\n\n" +
		"Nothing was uploaded. Use /debug share within 15 minutes to upload this summary, or /debug full to prepare the full report " +
		"with logs instead."
	if here(call) {
		said += " Use /debug local to view the full report without uploading anything."
	}
	return said
}

// collect builds and keeps the full masked report of cfg's profile with its full-log attachments for the session and summarizes its
// contents and destination.
func (c *commands) collect(ctx context.Context, call *slash.Call, cfg *config.Config, lines int) string {
	bundle := c.debug.Collect(ctx, cfg, lines, false, shared(ctx, call))
	c.keep(call, bundle.Token, cfg)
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

// share uploads the last report prepared by /debug in the current session, with the paste settings of the profile it is about.
func (c *commands) share(ctx context.Context, call *slash.Call) (string, error) {
	c.mu.Lock()
	made, ok := c.made[call.SessionID]
	c.mu.Unlock()
	if !ok {
		return "Nothing was uploaded. Run /debug to prepare the summary, or /debug full for the full report, and see its contents " +
			"and destination. Then use /debug share to upload it.", nil
	}
	cfg := made.cfg
	if cfg == nil {
		cfg = call.Config
	}
	shared, err := c.debug.Share(ctx, cfg, made.token)
	if err != nil {
		if errors.Is(err, debug.ErrExpired) {
			c.forget(call, made.token)
		}
		if here(call) {
			return "", fmt.Errorf("%w Use /debug local to view the report on this computer without uploading it.", err)
		}
		return "", err
	}
	c.forget(call, made.token)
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
