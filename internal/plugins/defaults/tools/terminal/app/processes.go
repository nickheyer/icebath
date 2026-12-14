package app

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context for the background process list and for a process output page
const processesContext = "tui.processes"

var processKeys = []keys.Action{
	{ID: "tui.processes.read", Context: processesContext, Label: "read", Doc: "Read the output of the background process", Default: []string{"enter"}},
	{ID: "tui.processes.kill", Context: processesContext, Label: "kill", Doc: "Kill the background process", Default: []string{"x"}},
	{ID: "tui.processes.kill.all", Context: processesContext, Label: "kill all", Doc: "Kill the selected session's running background processes",
		Default: []string{"X"}},
}

// Polling interval for refreshing open process lists and output pages
const refreshEvery = 2 * time.Second

// Usage text for /processes when given invalid arguments
const usage = "/processes accepts an ID to inspect output, or 'kill <id>' (e.g., /processes kill proc_ab12cd)."

// Registers the background processes screen, grouped by session with inspect and kill actions
func processScreen(conn *connect.Client) tui.Screen {
	processes := terminalv1connect.NewProcessServiceClient(conn)
	sessions := sessionsv1connect.NewSessionServiceClient(conn)
	return tui.Screen{
		ID:      "processes",
		Group:   tui.GroupAbilities,
		Order:   40,
		Title:   "Processes",
		Short:   "See and stop background processes",
		Slash:   []string{"processes", "ps"},
		Usage:   "[id|kill <id>]",
		Actions: processKeys,
		Where:   map[string]string{processesContext: "background processes"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			r := &roster{kit: kit, processes: processes, sessions: sessions, titles: map[string]string{}, firsts: map[string]string{}}
			if shown, ok := kit.Focused().(tui.Sessioned); ok {
				r.first = shown.Session()
			}
			switch words := strings.Fields(argument); {
			case len(words) == 0:
				return r.open(nil)
			case len(words) == 2 && words[0] == "kill":
				return r.with(words[1], func(p *terminalv1.Process) tea.Cmd { return r.ask(p, r.list.Confirm) })
			case len(words) == 1 && words[0] != "kill":
				return r.with(words[0], func(p *terminalv1.Process) tea.Cmd { return r.page(p.GetId()) })
			}
			return wm.Notify(usage, wm.Warn)
		},
	}
}

// Normalized process lifecycle status
type standing int

const (
	running standing = iota
	done
	failed
	killed
	lost
)

// Maps a process proto to its normalized status
func status(p *terminalv1.Process) standing {
	if p.GetStatus() != "exited" {
		return running
	}
	switch p.GetCompletionReason() {
	case "failed_start":
		return failed
	case "killed":
		return killed
	case "lost":
		return lost
	}
	if p.GetHasExitCode() && p.GetExitCode() != 0 {
		return failed
	}
	return done
}

// Formats an ended process's outcome and fixed exit timestamp
func endedAt(p *terminalv1.Process, at time.Time) string {
	when := moment(at)
	switch status(p) {
	case killed:
		return "Killed " + when
	case lost:
		return "Lost " + when
	}
	if p.GetCompletionReason() == "failed_start" {
		return "Failed to start " + when
	}
	if p.GetHasExitCode() {
		return "Ended " + when + " with exit code " + strconv.Itoa(int(p.GetExitCode()))
	}
	return "Ended " + when
}

// Formats a timestamp for inline clauses ("at 14:03" today, otherwise "on <date>")
func moment(at time.Time) string {
	local, now := at.Local(), time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return "at " + strs.When(at)
	}
	return "on " + strs.When(at)
}

// Formats a process name for confirmation prompts, falling back to its ID
func name(p *terminalv1.Process) string {
	command := plain(p.GetCommand())
	if command == "" {
		return plain(p.GetId())
	}
	return "“" + command + "”"
}

// Formats a missing-process message for id
func absent(id string) string {
	return "There is no background process " + id + "."
}

// Manages the background process list screen, polling state, and confirmation prompts
type roster struct {
	kit       *tui.Kit
	processes terminalv1connect.ProcessServiceClient
	sessions  sessionsv1connect.SessionServiceClient
	// Focused window's session ID, sorted to the top of the list
	first string
	hub   *cards.Hub
	list  *cards.List
	// Processes in display order: by session, with running processes first
	rows []*terminalv1.Process
	// Lookup maps rebuilt on each refresh
	byID     map[string]*terminalv1.Process
	headings map[string]string
	live     map[string]int
	// Session titles and initial message previews for untitled sessions
	titles, firsts map[string]string
	// Timestamp of the last refresh so uptimes advance smoothly between polls
	read    time.Time
	loaded  bool
	err     error
	polling bool
	// Monotonic request counters to discard stale responses
	asked, heard int
	// Sequence counter for in-flight status messages so user refreshes clear only their own notice
	noted int
}

// Opens the process list overlay and runs then after the initial load
func (r *roster) open(then func() tea.Cmd) tea.Cmd {
	t := r.kit.Env.Theme
	r.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Processes",
		Glyph:   t.Glyphs.Jobs,
		Key:     "processes",
		Context: processesContext,
		Primary: "tui.processes.read",
		Columns: []render.Column{{Flex: 1}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(r.rows))
			for i, p := range r.rows {
				rows[i] = r.cells(p)
			}
			return rows
		},
		Group:  func(i int) string { return r.heading(r.rows[i].GetSessionId()) },
		Detail: r.detail,
		Empty:  r.empty,
		Free:   map[string]bool{"hub.refresh": true},
		Hints:  r.hints,
		// Reload processes on refocus once initial load has completed
		OnFocus: func(*cards.List) tea.Cmd {
			if !r.loaded {
				return r.poll()
			}
			return tea.Batch(r.load(nil), r.poll())
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"tui.processes.read":     func(_ *cards.List, i int) tea.Cmd { return r.page(r.rows[i].GetId()) },
			"tui.processes.kill":     func(l *cards.List, i int) tea.Cmd { return r.ask(r.rows[i], l.Confirm) },
			"tui.processes.kill.all": func(l *cards.List, i int) tea.Cmd { return r.askAll(r.rows[i].GetSessionId(), l.Confirm) },
			"hub.refresh":            func(*cards.List, int) tea.Cmd { return r.reread() },
		},
	})
	r.list.ToggleDetail()
	r.hub = r.kit.Hub(r.list.Key(), r.list)
	return tea.Batch(r.kit.WM.ShowOverlay(r.hub), r.load(then), r.poll())
}

// Formats the command and status cells for process p
func (r *roster) cells(p *terminalv1.Process) []string {
	return []string{cmp.Or(plain(p.GetCommand()), "Background process"), r.state(p)}
}

// Opens the list, selects the process matching id, and invokes act
func (r *roster) with(id string, act func(p *terminalv1.Process) tea.Cmd) tea.Cmd {
	return r.open(func() tea.Cmd {
		r.busy("Finding background process " + plain(id) + "...")
		return tui.Async(func() func() tea.Cmd {
			found, err := r.processes.List(r.kit.Env.Ctx, &terminalv1.ListRequest{Id: id})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return r.hub.Fail("Could not load background processes. " + strs.Full(lang.Reason(err)))
				case len(found.GetProcesses()) == 0:
					return r.hub.Fail(absent(id))
				}
				r.hub.Quiet()
				p := found.GetProcesses()[0]
				r.hold(p.GetId())
				return act(p)
			}
		})
	})
}

// Displays a busy footer note and tracks it with r.noted
func (r *roster) busy(text string) {
	r.noted++
	r.hub.Busy(text)
}

// Reloads processes on user request and displays a spinner if none is active
func (r *roster) reread() tea.Cmd {
	if r.hub.Waiting() {
		return r.load(nil)
	}
	r.busy("Loading background processes...")
	mine := r.noted
	return r.load(func() tea.Cmd {
		if r.noted == mine && r.hub.Waiting() {
			r.hub.Quiet()
		}
		return nil
	})
}

// Selects the row matching id if present
func (r *roster) hold(id string) {
	for i, p := range r.rows {
		if p.GetId() == id {
			r.list.Select(i)
			return
		}
	}
}

// Returns key hints for the selected process row
func (r *roster) hints(_ *cards.List, i int) []wm.Hint {
	if i < 0 || i >= len(r.rows) {
		return nil
	}
	p := r.rows[i]
	out := []wm.Hint{{Action: "tui.processes.read"}}
	if status(p) == running {
		out = append(out, wm.Hint{Action: "tui.processes.kill"})
	}
	if n := r.runningIn(p.GetSessionId()); n > 1 || n == 1 && status(p) != running {
		out = append(out, wm.Hint{Action: "tui.processes.kill.all"})
	}
	return out
}

// Returns the number of running processes in session
func (r *roster) runningIn(session string) int {
	return r.live[session]
}

// Returns the list placeholder text when no rows are displayed
func (r *roster) empty() string {
	return tui.Waiting(r.loaded, r.err, "No background processes yet.")
}

// Returns a sanitized display label for session id
func (r *roster) named(id string) string {
	if id == "" {
		return "Started outside a session"
	}
	return plain(r.kit.SessionName(id, r.titles[id], r.firsts[id]))
}

// Returns the group heading for session id, disambiguating duplicate names
func (r *roster) heading(id string) string {
	if said, ok := r.headings[id]; ok {
		return said
	}
	return r.named(id)
}

// Formats the session label used in kill confirmation prompts
func (r *roster) of(session string) string {
	if session == "" {
		return "started outside a session"
	}
	return "in “" + r.heading(session) + "”"
}

// Returns elapsed duration since the last process refresh
func (r *roster) passed() time.Duration {
	if r.read.IsZero() {
		return 0
	}
	return max(time.Since(r.read), 0)
}

// Returns current process uptime, advancing running processes since the last refresh
func (r *roster) uptime(p *terminalv1.Process) time.Duration {
	up := time.Duration(p.GetUptimeSeconds()) * time.Second
	if status(p) == running {
		up += r.passed()
	}
	return up
}

// Returns the estimated exit timestamp for process p
func (r *roster) ended(p *terminalv1.Process) time.Time {
	return r.read.Add(-time.Duration(p.GetSinceExitSeconds()) * time.Second)
}

// Formats a colored status label for process p
func (r *roster) state(p *terminalv1.Process) string {
	t := r.kit.Env.Theme
	switch status(p) {
	case running:
		return render.Warm("Running for "+render.Clock(r.uptime(p)), t)
	case done:
		return render.Good("Done", t)
	case killed:
		return render.Dim("Killed", t)
	case lost:
		return render.Dim("Lost", t)
	}
	if p.GetCompletionReason() == "failed_start" {
		return render.Bad("Failed to start", t)
	}
	return render.Bad("Failed with exit code "+strconv.Itoa(int(p.GetExitCode())), t)
}

// Returns detail lines for the process at index i
func (r *roster) detail(i int) []string {
	if i < 0 || i >= len(r.rows) {
		return nil
	}
	t := r.kit.Env.Theme
	p := r.rows[i]
	var lines []string
	switch status(p) {
	case running:
	case lost:
		lines = append(lines, "Lost "+moment(r.ended(p))+". icebath can no longer track it.")
	default:
		lines = append(lines, "Ended "+moment(r.ended(p))+".")
	}
	if last := lastOutput(p.GetOutputTail()); last != "" {
		lines = append(lines, render.Dim("Last output: "+last, t))
	} else {
		lines = append(lines, render.Dim("No output yet.", t))
	}
	var facts []string
	if cwd := plain(p.GetCwd()); cwd != "" {
		facts = append(facts, "In "+cwd)
	}
	facts = append(facts, "Id: "+plain(p.GetId()))
	if pid := p.GetPid(); pid > 0 {
		facts = append(facts, "PID "+strconv.Itoa(int(pid)))
	}
	return append(lines, render.Dim(strings.Join(facts, " · "), t))
}

// Starts periodic process polling while the screen is visible
func (r *roster) poll() tea.Cmd {
	if r.polling {
		return nil
	}
	r.polling = true
	return r.tick()
}

// Waits for refreshEvery, then refreshes processes while visible
func (r *roster) tick() tea.Cmd {
	return tui.After(r.kit.Env.Ctx, refreshEvery, func() tea.Cmd {
		switch {
		case r.hub == nil || !r.hub.Shown():
			r.polling = false
			return nil
		case r.hub.Waiting():
			return r.tick()
		}
		return tea.Batch(r.load(nil), r.tick())
	})
}

// Fetches processes and missing session titles, preserving selection and dropping stale responses
func (r *roster) load(then func() tea.Cmd) tea.Cmd {
	r.asked++
	at, known := r.asked, maps.Clone(r.titles)
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		ctx := r.kit.Env.Ctx
		response, err := r.processes.List(ctx, &terminalv1.ListRequest{})
		// Collect sessions lacking a cached title
		var unknown []string
		for _, p := range response.GetProcesses() {
			if id := p.GetSessionId(); id != "" && known[id] == "" && !slices.Contains(unknown, id) {
				unknown = append(unknown, id)
			}
		}
		titles, firsts := map[string]string{}, map[string]string{}
		if len(unknown) > 0 {
			// Include all session states so active and archived sessions resolve titles
			listed, failed := r.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: unknown, IncludeArchived: true, IncludeHidden: true,
				IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}})
			if failed == nil {
				for _, id := range unknown {
					titles[id] = ""
				}
				for _, session := range listed.GetSessions() {
					titles[session.GetId()], firsts[session.GetId()] = session.GetTitle(), session.GetPreview()
				}
			}
		}
		read := time.Now()
		return func() tea.Cmd {
			if err == nil {
				maps.Copy(r.titles, titles)
				maps.Copy(r.firsts, firsts)
			}
			var failed tea.Cmd
			if at > r.heard {
				r.heard = at
				held := ""
				if i := r.list.Index(); i >= 0 && i < len(r.rows) && r.loaded {
					held = r.rows[i].GetId()
				}
				// Surface errors on the first failure after a success or on explicit user refresh
				if err != nil && (r.err == nil || then != nil) {
					failed = r.hub.Fail(lang.Reason(err))
				}
				r.err, r.loaded = err, true
				if err == nil {
					r.take(response.GetProcesses(), read)
				}
				r.list.Refresh()
				if held != "" {
					r.hold(held)
				}
			}
			if then != nil {
				return tea.Batch(failed, then())
			}
			return failed
		}
	})
}

// Updates stored rows, lookup maps, and disambiguated session headings
func (r *roster) take(processes []*terminalv1.Process, read time.Time) {
	r.rows, r.read = r.order(processes), read
	r.byID, r.live, r.headings = make(map[string]*terminalv1.Process, len(r.rows)), map[string]int{}, map[string]string{}
	var sessions []string
	alike := map[string]int{}
	for _, p := range r.rows {
		r.byID[p.GetId()] = p
		session := p.GetSessionId()
		if status(p) == running {
			r.live[session]++
		}
		if _, seen := r.headings[session]; !seen {
			r.headings[session] = r.named(session)
			alike[r.headings[session]]++
			sessions = append(sessions, session)
		}
	}
	for _, session := range sessions {
		if said := r.headings[session]; alike[said] > 1 {
			r.headings[session] = said + " · " + plain(session)
		}
	}
}

// Sorts processes with the focused session first, then running processes before ended processes
func (r *roster) order(processes []*terminalv1.Process) []*terminalv1.Process {
	rows := slices.Clone(processes)
	slices.SortStableFunc(rows, func(a, b *terminalv1.Process) int {
		ra, rb := status(a) == running, status(b) == running
		switch {
		case ra && !rb:
			return -1
		case rb && !ra:
			return 1
		case ra:
			return cmp.Compare(b.GetUptimeSeconds(), a.GetUptimeSeconds())
		}
		return cmp.Compare(a.GetSinceExitSeconds(), b.GetSinceExitSeconds())
	})
	rank := map[string]int{}
	if r.first != "" {
		rank[r.first] = -1
	}
	for _, p := range rows {
		if _, ok := rank[p.GetSessionId()]; !ok {
			rank[p.GetSessionId()] = len(rank)
		}
	}
	slices.SortStableFunc(rows, func(a, b *terminalv1.Process) int { return cmp.Compare(rank[a.GetSessionId()], rank[b.GetSessionId()]) })
	return rows
}

// Returns the cached process with id, or nil
func (r *roster) find(id string) *terminalv1.Process {
	return r.byID[id]
}

// Cached wrapped lines for a process output page
type outputShot struct {
	ok            bool
	w             int
	look          theme.ID
	listed        bool
	command, tail string
	lines         []string
}

// Pushes a live-updating output page for process id
func (r *roster) page(id string) tea.Cmd {
	var drawn outputShot
	page := cards.NewPage(r.kit.Env, cards.PageSpec{
		Title:   "Output of " + plain(id),
		Key:     "processes:output:" + id,
		Follow:  true,
		Context: processesContext,
		Lines: func(w int) []string {
			t := r.kit.Env.Theme
			p := r.find(id)
			if drawn.ok && drawn.w == w && drawn.look == t.ID() && drawn.listed == (p != nil) && drawn.command == p.GetCommand() &&
				drawn.tail == p.GetOutputTail() {
				return drawn.lines
			}
			drawn = outputShot{ok: true, w: w, look: t.ID(), listed: p != nil, command: p.GetCommand(), tail: p.GetOutputTail(),
				lines: outputLines(p, w, t)}
			return drawn.lines
		},
		Hints: func(*cards.Page) []wm.Hint {
			if p := r.find(id); p != nil && status(p) == running {
				return []wm.Hint{{Action: "tui.processes.kill"}}
			}
			return nil
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"tui.processes.kill": func(page *cards.Page) tea.Cmd {
				if p := r.find(id); p != nil {
					return r.ask(p, page.Confirm)
				}
				return nil
			},
		},
	})
	return tea.Batch(r.hub.Push(page), r.poll())
}

// Formats wrapped output lines for a process output page at width w
func outputLines(p *terminalv1.Process, w int, t theme.Theme) []string {
	if p == nil {
		return []string{render.Dim("This process is no longer listed.", t)}
	}
	width := max(w, 1)
	lines := strings.Split(render.Wrap(render.Dim(plain(p.GetCommand()), t), width), "\n")
	lines = append(lines, make([]string, space.Gap)...)
	rows := toolsapp.Text(p.GetOutputTail())
	if len(rows) == 0 {
		return append(lines, render.Dim("No output yet.", t))
	}
	for _, line := range rows {
		lines = append(lines, strings.Split(render.Wrap(line, width), "\n")...)
	}
	return lines
}

// Displays a status message in the hub footer while visible, or as a toast otherwise
func (r *roster) tell(text string, level wm.Level) tea.Cmd {
	if r.hub != nil && r.hub.Shown() {
		switch level {
		case wm.Error, wm.Warn:
			return r.hub.Fail(text)
		case wm.Success:
			return r.hub.Done(text)
		}
		return r.hub.Say(text, cards.NoteInfo)
	}
	return wm.Notify(text, level)
}

// Prompts for confirmation before killing a running process
func (r *roster) ask(p *terminalv1.Process, confirm func(cards.Question, func() tea.Cmd)) tea.Cmd {
	if status(p) != running {
		return r.tell(p.GetId()+" has already ended.", wm.Info)
	}
	id := p.GetId()
	confirm(cards.Question{Text: "Kill " + name(p) + "? It stops immediately, keeping only output printed so far.", Verb: "Kill"},
		func() tea.Cmd { return r.kill(id) })
	return nil
}

// Prompts for confirmation before killing all running processes in session
func (r *roster) askAll(session string, confirm func(cards.Question, func() tea.Cmd)) tea.Cmd {
	n := r.runningIn(session)
	if n == 0 {
		return nil
	}
	q := cards.Question{Text: "Kill the " + strconv.Itoa(n) + " running processes " + r.of(session) + "? They stop immediately, keeping only output printed so far.", Verb: "Kill all"}
	if n == 1 {
		q = cards.Question{Text: "Kill the running process " + r.of(session) + "? It stops immediately, keeping only output printed so far.",
			Verb: "Kill"}
	}
	confirm(q, func() tea.Cmd { return r.killAll(session) })
	return nil
}

// Kills process id and refreshes the process list
func (r *roster) kill(id string) tea.Cmd {
	r.busy("Killing " + plain(id) + "...")
	return tui.Async(func() func() tea.Cmd {
		response, err := r.processes.Kill(r.kit.Env.Ctx, &terminalv1.KillRequest{Id: id})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return r.tell("Could not kill "+id+". "+strs.Full(lang.Reason(err)), wm.Error)
			case response.GetStatus() == "killed":
				return tea.Batch(r.load(nil), r.tell("Killed "+id+".", wm.Success))
			case response.GetStatus() == "already_exited":
				return tea.Batch(r.load(nil), r.tell(id+" has already ended.", wm.Info))
			case response.GetStatus() == "not_found":
				return tea.Batch(r.load(nil), r.tell(absent(id), wm.Warn))
			}
			return r.tell("Could not kill "+id+". "+strs.Full(response.GetError()), wm.Error)
		}
	})
}

// Kills all running processes in session and refreshes the process list
func (r *roster) killAll(session string) tea.Cmd {
	r.busy("Killing running processes " + r.of(session) + "...")
	return tui.Async(func() func() tea.Cmd {
		response, err := r.processes.Stop(r.kit.Env.Ctx, &terminalv1.StopRequest{SessionId: session})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return r.tell("Could not kill background processes. "+strs.Full(lang.Reason(err)), wm.Error)
			case response.GetKilled() == 0:
				return tea.Batch(r.load(nil), r.tell("No background processes were running there.", wm.Info))
			}
			return tea.Batch(r.load(nil), r.tell("Killed "+strs.Count(int(response.GetKilled()), "background process")+".", wm.Success))
		}
	})
}
