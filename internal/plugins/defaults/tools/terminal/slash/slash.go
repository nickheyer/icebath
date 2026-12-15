package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	host *terminal.Terminal
	// Registered tools with background tasks that /stop terminates alongside processes.
	tools *tools.Registry
	// Session stores used to resolve session titles in /processes output.
	stores *sessions.Registry
}

func Register(registry *slash.Registry, stores *sessions.Registry, host *terminal.Terminal, toolset *tools.Registry) {
	registry.Register(commands{host: host, tools: toolset, stores: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "processes", Aliases: []string{"ps"}, Usage: "[id|kill <id>]", Help: "See and stop background processes", Run: c.processes},
		{Name: "stop", Help: "Stop this session's processes and subagents", Run: c.stop, Steers: true},
	}
}

// Usage error returned for invalid /processes arguments.
var errUsage = errors.New("/processes accepts a process ID to view output, or 'kill <id>' (e.g., /processes kill proc_ab12cd).")

// reach scopes /processes visibility to the active profile, and to the current session's processes for non-local surfaces.
type reach struct {
	cfg *config.Config
	// IDs of the session's processes, including those started before a compression and those of its subagents, or nil for the whole
	// profile.
	family map[string]bool
}

// sees reports whether view is within the caller's scope.
func (r reach) sees(view terminal.View) bool {
	return view.Of(r.cfg) && (r.family == nil || r.family[view.ID])
}

// processes lists, inspects, or kills background processes within the caller's profile or session scope.
func (c commands) processes(ctx context.Context, call *slash.Call) (string, error) {
	r := reach{cfg: call.Config}
	if !c.own(ctx, call) {
		r.family = map[string]bool{}
		for _, view := range c.host.Jobs.Family(r.cfg, call.SessionID) {
			r.family[view.ID] = true
		}
	}
	switch words := strings.Fields(call.Argument); {
	case len(words) == 0:
		return c.list(ctx, call.SessionID, r), nil
	case len(words) == 2 && words[0] == "kill":
		return c.kill(ctx, words[1], r)
	case len(words) == 1 && words[0] != "kill":
		return c.read(words[0], r)
	}
	return "", errUsage
}

// here lists interactive local surfaces where users have profile-wide process visibility.
var here = map[string]bool{"": true, "tui": true, "cli": true, "oneshot": true, "local": true, "desktop": true, "acp": true}

// own reports whether the command has profile-wide process visibility: its session belongs to the active profile and the caller is a
// local interactive user. Checks the invocation platform and author rather than the session's last-used surface so chat-scheduled runs
// stay scoped to their own session even when a local UI is viewing it.
func (c commands) own(ctx context.Context, call *slash.Call) bool {
	if tools.AuthorOf(ctx) != (tools.Author{}) || !here[strings.ToLower(strings.TrimSpace(call.Platform))] {
		return false
	}
	store, err := c.stores.Of(call.Config)
	if err != nil {
		return false
	}
	found, err := store.Get(ctx, call.SessionID)
	return err == nil && found.GetProfile() == call.Config.Profile()
}

// find looks up a visible process by full ID, proc_ prefix, or 4+ character short suffix.
func (c commands) find(id string, r reach) (terminal.View, bool) {
	id = strings.TrimSpace(id)
	query := id
	if !strings.HasPrefix(query, "proc_") {
		query = "proc_" + query
	}
	var started []terminal.View
	for _, view := range c.host.Jobs.Views("") {
		switch {
		case !r.sees(view):
		case view.ID == id:
			return view, true
		case len(query)-len("proc_") >= 4 && strings.HasPrefix(view.ID, query):
			started = append(started, view)
		}
	}
	if len(started) == 1 {
		return started[0], true
	}
	return terminal.View{}, false
}

func (c commands) list(ctx context.Context, session string, r reach) string {
	views := order(slices.DeleteFunc(c.host.Jobs.Views(""), func(view terminal.View) bool { return !r.sees(view) }))
	if len(views) == 0 {
		return "No background processes."
	}
	// Order the current session first, followed by other sessions in appearance order.
	var ids []string
	for _, view := range views {
		if !slices.Contains(ids, view.Session) {
			ids = append(ids, view.Session)
		}
	}
	if at := slices.Index(ids, session); at > 0 {
		ids = slices.Insert(slices.Delete(ids, at, at+1), 0, session)
	}
	titles := c.titles(ctx, r.cfg, ids)
	var out strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&out, "**%s**\n", heading(id, titles))
		for _, view := range views {
			if view.Session != id {
				continue
			}
			fmt.Fprintf(&out, "- `%s` · %s · `%s`\n", view.ID, state(view), strs.Line(view.Command))
			if line := strs.Last(view.Tail); line != "" {
				fmt.Fprintf(&out, "  Last output: %s\n", strs.Line(line))
			}
		}
	}
	out.WriteString("\nRun /processes <id> to view output, or /processes kill <id> to stop a process.")
	return out.String()
}

// order sorts running processes oldest-first, followed by exited processes newest-first.
func order(views []terminal.View) []terminal.View {
	views = slices.Clone(views)
	slices.SortStableFunc(views, func(a, b terminal.View) int {
		ra, rb := a.Status == "running", b.Status == "running"
		switch {
		case ra && !rb:
			return -1
		case rb && !ra:
			return 1
		case ra:
			return a.Started.Compare(b.Started)
		}
		return b.Ended.Compare(a.Ended)
	})
	return views
}

// titles fetches session titles by ID from the profile's session store.
func (c commands) titles(ctx context.Context, cfg *config.Config, ids []string) map[string]string {
	titles := map[string]string{}
	store, err := c.stores.Of(cfg)
	if err != nil {
		return titles
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if session, err := store.Get(ctx, id); err == nil {
			titles[id] = session.GetTitle()
		}
	}
	return titles
}

// heading returns the display heading for a session ID.
func heading(id string, titles map[string]string) string {
	switch {
	case id == "":
		return "Started outside a session"
	case titles[id] != "":
		return titles[id]
	}
	// Fall back to the session ID when no title is set.
	return id
}

// state formats a process's running duration or exit reason and elapsed time.
func state(view terminal.View) string {
	if view.Status == "running" {
		return "Running for " + strs.Rounded(time.Since(view.Started))
	}
	ago := strs.Rounded(time.Since(view.Ended)) + " ago"
	switch {
	case view.Reason == "killed":
		return "Killed " + ago
	case view.Reason == "lost":
		return "Lost " + ago
	case view.Reason == "failed_start":
		return "Failed to start " + ago
	case view.Code != nil:
		return fmt.Sprintf("Ended %s with exit code %d", ago, *view.Code)
	}
	return "Ended " + ago
}

// absent returns a not-found error for a process ID.
func absent(id string) error {
	return fmt.Errorf("Background process %s not found.", id)
}

func (c commands) read(id string, r reach) (string, error) {
	view, ok := c.find(id, r)
	if !ok {
		return "", absent(id)
	}
	head := fmt.Sprintf("`%s` · %s · `%s`", view.ID, state(view), strs.Line(view.Command))
	if strings.TrimSpace(view.Tail) == "" {
		return head + "\n\nNo output yet.", nil
	}
	return head + "\n\n```\n" + strings.TrimRight(view.Tail, "\n") + "\n```", nil
}

// kill terminates a visible background process.
func (c commands) kill(ctx context.Context, id string, r reach) (string, error) {
	view, ok := c.find(id, r)
	if !ok {
		return "", absent(id)
	}
	report := c.host.Jobs.Kill(ctx, r.cfg, "", view.ID, "process.kill", false)
	switch report.Status {
	case "killed":
		return "Killed " + view.ID + ".", nil
	case "already_exited":
		return view.ID + " had already ended.", nil
	case "not_found":
		return "", absent(view.ID)
	}
	return "", fmt.Errorf("Failed to kill %s: %s", view.ID, strs.Full(cmp.Or(report.Error, "Unknown reason.")))
}

// stop kills all running background processes and cancels active tool tasks (such as subagents) for the session.
func (c commands) stop(ctx context.Context, call *slash.Call) (string, error) {
	// The session's processes include those started before a compression and those of its subagents.
	killed := c.host.Jobs.KillFamily(ctx, call.Config, call.SessionID, "process.stop", false)
	ended := c.tools.Stop(call.SessionID)
	var notes []string
	if killed > 0 {
		notes = append(notes, "Stopped "+strs.Count(killed, "background process")+".")
	}
	switch ended {
	case 0:
	case 1:
		notes = append(notes, "Stopped 1 subagent; partial results will still be returned.")
	default:
		notes = append(notes, "Stopped "+strs.Count(ended, "subagent")+"; partial results will still be returned.")
	}
	if len(notes) == 0 {
		return "Nothing was running in this session.", nil
	}
	return strings.Join(notes, " "), nil
}
