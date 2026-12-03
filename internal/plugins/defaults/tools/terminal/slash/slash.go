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
	// Tools of every plugin, whose background work of a session /stop ends with its processes
	tools *tools.Registry
	// Session stores, whose titles name the sessions /processes lists the processes under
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

// What /processes takes, said when it is given something else
var errUsage = errors.New("/processes takes an id to show its output, or kill and an id, such as /processes kill proc_ab12cd.")

// Which processes a /processes may reach: those of the profile of the session it was typed in, and of that session alone unless the
// person at this computer typed it
type reach struct {
	cfg     *config.Config
	session string
}

// Whether the process is one the command may see
func (r reach) sees(view terminal.View) bool {
	return view.Profile == r.cfg.Profile() && (r.session == "" || view.Session == r.session)
}

// Lists every background process of the session's profile under the title of its session, this session's first, shows one's output, or
// kills one, in whichever session of the profile it runs: what the processes screen of the app does, by the same rules. That is for the
// person at this computer; typed in a session of any other origin, such as one a chat app, a schedule or another program started, it
// lists, shows and kills the processes of that session alone. A session never reaches the processes of another profile
func (c commands) processes(ctx context.Context, call *slash.Call) (string, error) {
	r := reach{cfg: call.Config}
	if !c.own(ctx, r.cfg, call.SessionID) {
		r.session = call.SessionID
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

// Surfaces a person works in at this computer: the app, the icebath chat command at a shell, with one question or many, and a code
// editor, which shows the sessions it follows. A session a subagent, a schedule, a chat app or a program that names a surface of its own has now is none of
// them
var here = map[string]bool{"": true, "tui": true, "cli": true, "oneshot": true, "local": true, "desktop": true, "acp": true}

// Whether the session is one of the profile that the person at this computer works in, who may see and kill the processes of every
// session of the profile; false for one that can't be read
func (c commands) own(ctx context.Context, cfg *config.Config, session string) bool {
	store, err := c.stores.Of(cfg)
	if err != nil {
		return false
	}
	found, err := store.Get(ctx, session)
	return err == nil && found.GetProfile() == cfg.Profile() && here[sessions.Surface(found)]
}

// The process of the id, or the one whose id starts with it as the processes screen reads a short one, a bare tail standing for proc_ and
// that tail, among those the command may see: any of the profile for the person at this computer, else one of the session alone
func (c commands) find(id string, r reach) (terminal.View, bool) {
	id = strings.TrimSpace(id)
	query := id
	if !strings.HasPrefix(query, "proc_") {
		query = "proc_" + query
	}
	var started []terminal.View
	for _, view := range c.host.Jobs.Views(r.session) {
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
	views := order(slices.DeleteFunc(c.host.Jobs.Views(r.session), func(view terminal.View) bool { return !r.sees(view) }))
	if len(views) == 0 {
		return "No background processes. Commands the agent leaves running show here."
	}
	// This session first, then the others in the order of their first process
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
			fmt.Fprintf(&out, "- `%s` · %s · `%s`\n", view.ID, state(view), strs.Clip(strs.Line(view.Command), 80))
			if line := strs.Last(view.Tail); line != "" {
				fmt.Fprintf(&out, "  Last output: %s\n", strs.Clip(strs.Line(line), 120))
			}
		}
	}
	out.WriteString("\n/processes and an id shows the output of one, and /processes kill and an id kills it.")
	return out.String()
}

// Processes in the order a person looks for them: running ones first, the longest running first, then those that ended, the latest first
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

// Titles of the sessions by id, read from the store the settings of the profile name; one it cannot read has none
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

// Heading of the processes of a session: its title, or what stands for a session that has none
func heading(id string, titles map[string]string) string {
	switch {
	case id == "":
		return "Started outside a session"
	case titles[id] != "":
		return titles[id]
	}
	// A session with no title is named by the start of its id
	return strs.Head(id, 8)
}

// How the process stands: running and for how long, or how it ended and how long ago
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

// Sentence saying no process has the id
func absent(id string) error {
	return fmt.Errorf("There is no background process %s.", id)
}

func (c commands) read(id string, r reach) (string, error) {
	view, ok := c.find(id, r)
	if !ok {
		return "", absent(id)
	}
	head := fmt.Sprintf("`%s` · %s · `%s`", view.ID, state(view), strs.Clip(strs.Line(view.Command), 80))
	if strings.TrimSpace(view.Tail) == "" {
		return head + "\n\nNo output yet.", nil
	}
	return head + "\n\n```\n" + strings.TrimRight(view.Tail, "\n") + "\n```", nil
}

// Kills the process the command may see, in whichever session of the profile it runs, by the same call as the processes screen of the app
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
	return "", fmt.Errorf("Could not kill %s. %s", view.ID, strs.Full(cmp.Or(report.Error, "The reason is not known.")))
}

// Kills every running background process of the session and ends the background work its tools keep, such as running subagents
func (c commands) stop(ctx context.Context, call *slash.Call) (string, error) {
	killed := c.host.Jobs.KillAll(ctx, call.SessionID, "process.stop", false)
	ended := c.tools.Stop(call.SessionID)
	var said []string
	if killed > 0 {
		said = append(said, "Stopped "+strs.Count(killed, "background process")+".")
	}
	switch ended {
	case 0:
	case 1:
		said = append(said, "Stopped 1 subagent, and what it did so far still comes back.")
	default:
		said = append(said, "Stopped "+strs.Count(ended, "subagent")+", and what they did so far still comes back.")
	}
	if len(said) == 0 {
		return "Nothing was running in this session.", nil
	}
	return strings.Join(said, " "), nil
}
