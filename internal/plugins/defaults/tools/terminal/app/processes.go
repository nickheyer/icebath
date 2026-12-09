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

// How often an open list or output page reads the processes again, so times and output stay current
const refreshEvery = 2 * time.Second

// Usage text for /processes, shown when it gets anything else
const usage = "/processes takes an id to show its output, or kill and an id, such as /processes kill proc_ab12cd."

// Background processes screen for every session: it lists them under their session titles, reads their output and kills them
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

// Process status
type standing int

const (
	running standing = iota
	done
	failed
	killed
	lost
)

// Returns the process status: running until it exited, then based on how it ended or its exit code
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

// endedAt returns an ended process's outcome and its moment, as the start of a sentence: "Ended at 14:03 with exit code 1", "Killed at
// 09:12". The moment never changes, so the text never goes stale between two process readings.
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

// moment returns when something happened, for after a verb: "at 14:03" for today, otherwise "on" and the day.
func moment(at time.Time) string {
	local, now := at.Local(), time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return "at " + strs.When(at)
	}
	return "on " + strs.When(at)
}

// name returns what a question calls a process: its full command in quotes, or its id when it has no command.
func name(p *terminalv1.Process) string {
	command := plain(p.GetCommand())
	if command == "" {
		return plain(p.GetId())
	}
	return "“" + command + "”"
}

// Sentence saying no process has the id
func absent(id string) string {
	return "There is no background process " + id + "."
}

// Background processes from every session, listed under their session titles with the focused window's session first, and read again
// while the list or an output page shows. Enter reads the selected process's output, x kills it and X kills every running process in its
// session, each after a question
type roster struct {
	kit       *tui.Kit
	processes terminalv1connect.ProcessServiceClient
	sessions  sessionsv1connect.SessionServiceClient
	// Focused window's session, which the list shows first
	first string
	hub   *cards.Hub
	list  *cards.List
	// Processes in the order shown: by session, running ones first within each
	rows []*terminalv1.Process
	// Lookups the rows and the questions use, rebuilt each time the processes are read: each process by its id, and by session id, the
	// heading for its processes and how many of them still run
	byID     map[string]*terminalv1.Process
	headings map[string]string
	live     map[string]int
	// titles maps session IDs to titles, read once for each session the processes name and again while a session has no title. firsts maps
	// session IDs to their first message, read along with the title, which serves as the name of an untitled session
	titles, firsts map[string]string
	// When the processes were last read, so times count on between two reads
	read    time.Time
	loaded  bool
	err     error
	polling bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of in-flight notes the roster put under the list, so a reread the user asked for clears only its own note
	noted int
}

// Opens the list over the screen, then runs then once the processes were first read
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
		// When the list comes back into view, for example after the output page over it closed, it reads the processes again. Before the
		// first read lands it only starts polling, since opening the list reads them already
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
	return tea.Batch(r.kit.WM.ShowOverlay(r.hub), r.load(then))
}

// cells returns a process's row cells: its command, made safe to draw on one line, and its status
func (r *roster) cells(p *terminalv1.Process) []string {
	return []string{cmp.Or(plain(p.GetCommand()), "Background process"), r.state(p)}
}

// Opens the list, then selects the process with the id, or the first process with an id starting with it, and runs act with it. It
// reports when no process has the id
func (r *roster) with(id string, act func(p *terminalv1.Process) tea.Cmd) tea.Cmd {
	return r.open(func() tea.Cmd {
		r.busy("Finding the background process " + plain(id) + "...")
		return tui.Async(func() func() tea.Cmd {
			found, err := r.processes.List(r.kit.Env.Ctx, &terminalv1.ListRequest{Id: id})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return r.hub.Fail("Could not read the background processes. " + strs.Full(lang.Reason(err)))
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

// Says under the list that work is in flight, beside a spinner until its answer says how it went
func (r *roster) busy(text string) {
	r.noted++
	r.hub.Busy(text)
}

// reread reads the processes again because the user asked, with a spinner in the hub's footer until they arrive, unless other work in
// progress already shows a spinner. A failed read raises its reason as a toast.
func (r *roster) reread() tea.Cmd {
	if r.hub.Waiting() {
		return r.load(nil)
	}
	r.busy("Reading the background processes...")
	mine := r.noted
	return r.load(func() tea.Cmd {
		if r.noted == mine && r.hub.Waiting() {
			r.hub.Quiet()
		}
		return nil
	})
}

// Selects the process with the id when it is listed
func (r *roster) hold(id string) {
	for i, p := range r.rows {
		if p.GetId() == id {
			r.list.Select(i)
			return
		}
	}
}

// Buttons for the selected process: reading its output, killing it while it runs, and killing every running process in its session when
// that is more than killing this one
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

// Counts the session's processes that still run
func (r *roster) runningIn(session string) int {
	return r.live[session]
}

// empty returns the list's static text while it has no rows: the loading text beside a spinner, the kit's failed text, or its empty text.
func (r *roster) empty() string {
	return tui.Waiting(r.loaded, r.err, "No background processes yet.")
}

// named returns the name a session goes by everywhere in this terminal (tui.Kit.SessionName), from its title and its first message as read,
// made safe to draw on one line since both are stored text, and what stands for processes started outside a session.
func (r *roster) named(id string) string {
	if id == "" {
		return "Started outside a session"
	}
	return plain(r.kit.SessionName(id, r.titles[id], r.firsts[id]))
}

// heading returns a session's process heading: its title, with its id where another listed session has the same title
func (r *roster) heading(id string) string {
	if said, ok := r.headings[id]; ok {
		return said
	}
	return r.named(id)
}

// The session a question names: by its heading, or as those started outside one
func (r *roster) of(session string) string {
	if session == "" {
		return "started outside a session"
	}
	return "of “" + r.heading(session) + "”"
}

// Time passed since the processes were read, so the times they report count on between two reads
func (r *roster) passed() time.Duration {
	if r.read.IsZero() {
		return 0
	}
	return max(time.Since(r.read), 0)
}

// How long the process ran, counted on to now while it runs
func (r *roster) uptime(p *terminalv1.Process) time.Duration {
	up := time.Duration(p.GetUptimeSeconds()) * time.Second
	if status(p) == running {
		up += r.passed()
	}
	return up
}

// ended returns the moment the process ended, from the time since its end as read.
func (r *roster) ended(p *terminalv1.Process) time.Time {
	return r.read.Add(-time.Duration(p.GetSinceExitSeconds()) * time.Second)
}

// state returns the process's status in a few words, colored by the status. Its running time keeps every part it reached (render.Clock).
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

// detail returns the lines under the list about the selected process, beyond its row: when it ended, what it printed last, then where it
// runs and its ids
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
		lines = append(lines, "Lost "+moment(r.ended(p))+". icebath can no longer follow it.")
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

// Starts reading the processes every few seconds while the list or an output page shows, unless that already runs
func (r *roster) poll() tea.Cmd {
	if r.polling {
		return nil
	}
	r.polling = true
	return r.tick()
}

// Reads the processes after a while, then again while the screen still shows. Only the wait runs off the app's loop, and the roster's
// state, such as the titles it read, is touched on the loop only
func (r *roster) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refreshEvery)
		return func() tea.Cmd {
			if r.hub == nil || !r.hub.Shown() {
				r.polling = false
				return nil
			}
			return r.load(r.tick)
		}
	})
}

// Reads the processes, plus the titles not known yet for their sessions, then runs then. The selected process stays selected. A read that
// answers after a later read is dropped, because the later read is more current
func (r *roster) load(then func() tea.Cmd) tea.Cmd {
	r.asked++
	at, known := r.asked, maps.Clone(r.titles)
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		ctx := r.kit.Env.Ctx
		response, err := r.processes.List(ctx, &terminalv1.ListRequest{})
		// unknown lists sessions not read yet, and sessions without a title at the last read, which might have a title now
		var unknown []string
		for _, p := range response.GetProcesses() {
			if id := p.GetSessionId(); id != "" && known[id] == "" && !slices.Contains(unknown, id) {
				unknown = append(unknown, id)
			}
		}
		titles, firsts := map[string]string{}, map[string]string{}
		if len(unknown) > 0 {
			// Each session the processes name, whatever state it is in, so an open one has its title too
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
				// The first failure after a good read, and a read the user asked for, raise the reason as a toast, so the poll's reads do not
				// repeat it. The rows that were read stay, with their times counting from the last good read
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

// take keeps the processes from a reading in the order shown, with the lookups that the rows and the questions use: each process by its
// id, each session's running count, and each session's heading, which is the session's name with its id after it where another listed
// session has the same name.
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

// Sorts processes in the order a user looks for them: the focused window's session first, then every other session in the order its first
// process appears. Within a session, running processes come first, longest running first, then ended processes, most recently ended first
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

// Finds the process with the id in the last reading
func (r *roster) find(id string) *terminalv1.Process {
	return r.byID[id]
}

// Cached lines a process output page last drew, with the inputs they came from: the width, the look, the command and the output, and
// whether the process was listed
type outputShot struct {
	ok            bool
	w             int
	look          theme.ID
	listed        bool
	command, tail string
	lines         []string
}

// Opens the process output page over the list, read again while it shows so a running process's output keeps following. x kills it from
// there. Its lines are wrapped again only once the output, the width or the look changed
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

// outputLines returns the lines for a process output page at the width: its command, a gap, then its last output as toolsapp.Text draws
// it, each wrapped to the width. It says that the process is no longer listed when p is nil.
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

// Says how something ended under the list while it shows, otherwise in a toast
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

// Asks before it kills the process, which cannot be undone. For a process that already ended it only reports that it ended
func (r *roster) ask(p *terminalv1.Process, confirm func(cards.Question, func() tea.Cmd)) tea.Cmd {
	if status(p) != running {
		return r.tell(p.GetId()+" had already ended.", wm.Info)
	}
	id := p.GetId()
	confirm(cards.Question{Text: "Kill " + name(p) + "? It stops at once, and only what it printed so far is kept.", Verb: "Kill"},
		func() tea.Cmd { return r.kill(id) })
	return nil
}

// Asks before it kills every running process in the session, naming the session and how many processes run
func (r *roster) askAll(session string, confirm func(cards.Question, func() tea.Cmd)) tea.Cmd {
	n := r.runningIn(session)
	if n == 0 {
		return nil
	}
	q := cards.Question{Text: "Kill the " + strconv.Itoa(n) + " running processes " + r.of(session) + "? They stop at once, and only what they " +
		"printed so far is kept.", Verb: "Kill all"}
	if n == 1 {
		q = cards.Question{Text: "Kill the running process " + r.of(session) + "? It stops at once, and only what it printed so far is kept.",
			Verb: "Kill"}
	}
	confirm(q, func() tea.Cmd { return r.killAll(session) })
	return nil
}

// Kills the process with the id, in whichever session it runs, then reads the processes again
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
				return tea.Batch(r.load(nil), r.tell(id+" had already ended.", wm.Info))
			case response.GetStatus() == "not_found":
				return tea.Batch(r.load(nil), r.tell(absent(id), wm.Warn))
			}
			return r.tell("Could not kill "+id+". "+strs.Full(response.GetError()), wm.Error)
		}
	})
}

// Kills every running process in the session, then reads the processes again
func (r *roster) killAll(session string) tea.Cmd {
	r.busy("Killing the running processes " + r.of(session) + "...")
	return tui.Async(func() func() tea.Cmd {
		response, err := r.processes.Stop(r.kit.Env.Ctx, &terminalv1.StopRequest{SessionId: session})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return r.tell("Could not kill the background processes. "+strs.Full(lang.Reason(err)), wm.Error)
			case response.GetKilled() == 0:
				return tea.Batch(r.load(nil), r.tell("No background process was running there.", wm.Info))
			}
			return tea.Batch(r.load(nil), r.tell("Killed "+strs.Count(int(response.GetKilled()), "background process")+".", wm.Success))
		}
	})
}
