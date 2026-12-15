// Package app implements the Loops TUI screen for viewing, creating, pausing, resuming, and stopping session loops and heartbeats.
package app

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	loopsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the TUI screen identifier for Loops.
const Screen = "loops"

const loopsContext = "loops"

// Polling interval while the Loops screen is visible.
const refresh = 3 * time.Second

// Loop kind identifiers matching the RPC schema.
const (
	kindLoop      = "loop"
	kindHeartbeat = "heartbeat"
)

var loopKeys = []keys.Action{
	{ID: "loops.pause", Context: loopsContext, Label: "pause", Doc: "Pause or resume the selected loop", Default: []string{"p"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := loopsv1connect.NewLoopsServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   58,
		Title:   "Loops",
		Short:   "Repeat prompts in a session",
		Slash:   []string{"loops"},
		Usage:   "[@profile] [add]",
		Actions: loopKeys,
		Where:   map[string]string{loopsContext: "loops"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(rest)
		},
	}}
}

// page manages state for the Loops list screen for a single profile.
type page struct {
	kit     *tui.Kit
	service loopsv1connect.LoopsServiceClient
	// Target profile when opened; empty uses the active profile.
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Most recent response and slice of loops shown in the list.
	listed *loopsv1.ListResponse
	loops  []*loopsv1.Loop
	loaded bool
	err    error
	// Monotonic request counter and latest applied response ID to discard stale responses.
	asked, heard int
	// Incremented when listed loops change, paired with the cached row table.
	gen      int
	table    table
	watching bool
	// True while a user-initiated read is in progress so footer errors surface on demand.
	reading bool
}

// table caches rendered list rows by generation and theme, refreshing time-based rows once per second and reusing the slice until minute boundaries or text changes.
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// of returns cached rows when generation, theme, and optional 1-second clock tick match, rebuilding otherwise.
func (t *table) of(gen int, look theme.ID, clocked bool, build func() [][]string) [][]string {
	now := time.Now()
	same := t.ok && t.gen == gen && t.look == look
	if same && (!clocked || now.Sub(t.at) < time.Second) {
		return t.rows
	}
	rows := build()
	if same && now.Truncate(time.Minute).Equal(t.at.Truncate(time.Minute)) &&
		slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Loops",
		Glyph:   t.Glyphs.Flow,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{loopsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}, {}, {}},
		// Rebuild rows only when loops or theme change, or once per second for relative timestamps.
		Rows: func() [][]string {
			return p.table.of(p.gen, p.kit.Env.Theme.ID(), true, func() [][]string {
				rows := make([][]string, len(p.loops))
				for i, loop := range p.loops {
					rows[i] = p.cells(loop)
				}
				return rows
			})
		},
		Group: func(i int) string {
			return cmp.Or(p.loops[i].GetTitle(), "Session "+p.loops[i].GetSession())
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.loops) {
				return nil
			}
			return p.detail(p.loops[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.loops) {
				return nil
			}
			return loopFacts(p.loops[i])
		},
		Empty: func() string {
			if !p.loaded {
				// The hub footer displays the initial loading spinner.
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No loops yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			add := wm.Hint{Action: "hub.add", Label: "add"}
			if i < 0 || i >= len(p.loops) {
				return []wm.Hint{add}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
			switch p.loops[i].GetState() {
			case "active":
				hints = append(hints, wm.Hint{Action: "loops.pause", Label: "pause"})
			case "paused":
				hints = append(hints, wm.Hint{Action: "loops.pause", Label: "resume"})
			}
			return append(hints, wm.Hint{Action: "hub.edit", Label: "folders"}, wm.Hint{Action: "hub.remove", Label: "stop"}, add)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(p.hub.Leave(), p.kit.OpenSession(p.profile, p.loops[i].GetSession()))
			},
			"hub.add":  func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.edit": func(_ *cards.List, i int) tea.Cmd { return p.folders(p.loops[i]) },
			"loops.pause": func(_ *cards.List, i int) tea.Cmd {
				switch loop := p.loops[i]; loop.GetState() {
				case "active":
					return p.change(loop, "Pausing...", p.service.Pause)
				case "paused":
					return p.change(loop, "Resuming...", p.service.Resume)
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				loop := p.loops[i]
				l.Confirm(cards.Question{Text: "Stop the " + loop.GetKind() + " for " + named(loop) + "?", Verb: "Stop", Deletes: true},
					func() tea.Cmd { return p.change(loop, "Stopping...", p.service.Stop) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading loops...")
				p.reading = true
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Loading loops...")
	p.reading = true
	var then func() tea.Cmd
	if strings.TrimSpace(argument) == "add" {
		then = p.add
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// named returns a human-readable session label for a loop confirmation prompt.
func named(loop *loopsv1.Loop) string {
	return cmp.Or(loop.GetTitle(), "session "+loop.GetSession())
}

// timeOf converts a protobuf timestamp to time.Time, returning zero when nil.
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// cells formats the table columns for one loop row: kind, prompt, cadence, and state.
func (p *page) cells(loop *loopsv1.Loop) []string {
	t := p.kit.Env.Theme
	kind := "Loop"
	if loop.GetKind() == kindHeartbeat {
		kind = "Heartbeat"
	}
	state := ""
	switch {
	case loop.GetRunning():
		state = render.Cool(t.Glyphs.Live+" Running now", t)
	case loop.GetState() == "paused":
		state = render.Dim(t.Glyphs.Hollow+" Paused", t)
	case loop.GetState() == "done":
		state = render.Dim(t.Glyphs.Done+" Ended", t)
	case loop.GetDeferred():
		state = render.Dim(t.Glyphs.Hollow+" Waiting for the goal", t)
	case loop.GetNext() != nil:
		state = render.Good(t.Glyphs.Active+" Next "+strs.Relative(timeOf(loop.GetNext())), t)
	default:
		state = render.Good(t.Glyphs.Active+" On", t)
	}
	return []string{kind, strs.Line(loop.GetPrompt()), render.Dim(loop.GetCadence(), t), state}
}

// detail formats the expanded detail lines for a loop: stop reason (if any) followed by the full prompt.
func (p *page) detail(loop *loopsv1.Loop) []string {
	var reason []string
	if loop.GetReason() != "" {
		reason = []string{render.Warm(strs.Full(loop.GetReason()), p.kit.Env.Theme)}
	}
	return render.Blocks(reason, strings.Split(render.Untab(loop.GetPrompt()), "\n"))
}

// loopFacts formats the wakeup count, last run time, stop condition and writable folder facts for a loop.
func loopFacts(loop *loopsv1.Loop) []render.Fact {
	runs := strs.Count(int(loop.GetRuns()), "wakeup")
	switch {
	case loop.GetTimes() > 0 && loop.GetBudget():
		runs = strconv.Itoa(int(loop.GetRuns())) + " of at most " + strs.Count(int(loop.GetTimes()), "wakeup") + " before it pauses"
	case loop.GetTimes() > 0:
		runs = strconv.Itoa(int(loop.GetRuns())) + " of " + strs.Count(int(loop.GetTimes()), "wakeup")
	}
	last, set := "", ""
	if at := timeOf(loop.GetLast()); !at.IsZero() {
		last = strs.Relative(at)
	}
	if at := timeOf(loop.GetCreated()); !at.IsZero() {
		set = strs.Relative(at)
	}
	return []render.Fact{{Label: "Wakeups", Value: runs}, {Label: "Last", Value: last}, {Label: "Set", Value: set},
		{Label: "Ends when", Value: loop.GetUntil()}, {Label: "Writable", Value: strings.Join(loop.GetWritable(), ", ")}}
}

// load fetches loops asynchronously, ignores out-of-order replies, and runs then afterward.
// Errors surface as toasts only for explicit refreshes or on the first failure after a healthy read.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	before := p.listed
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &loopsv1.ListRequest{Profile: p.profile})
		// Compare responses off the UI goroutine to avoid unnecessary list refreshes.
		same := err == nil && before != nil && proto.Equal(listed, before)
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				asked := p.reading
				if p.reading {
					p.reading = false
					p.hub.Quiet()
				}
				if err != nil && (asked || p.err == nil) {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
				changed := err != nil || p.err != nil || !same || p.listed != before
				p.loaded, p.err = true, err
				if err == nil && changed {
					p.listed, p.loops = listed, listed.GetLoops()
					p.gen++
				}
				if changed {
					p.list.Refresh()
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// watch starts periodic polling while the screen is visible, maintaining a single active tick chain.
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting():
			return p.tick()
		}
		return tea.Batch(p.load(nil), p.tick())
	})
}

// change applies a pause, resume, or stop RPC to loop and reloads the list.
func (p *page) change(loop *loopsv1.Loop, busy string,
	call func(context.Context, *loopsv1.LoopRequest) (*loopsv1.ChangeResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, func() (*loopsv1.ChangeResponse, error) {
		return call(p.kit.Env.Ctx, &loopsv1.LoopRequest{Profile: p.profile, Session: loop.GetSession(), Kind: loop.GetKind()})
	}, func(changed *loopsv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// add opens the creation form for a loop or heartbeat on the focused session.
func (p *page) add() tea.Cmd {
	sessions := p.kit.Sessions()
	if len(sessions) == 0 {
		return p.hub.Fail("Open a session before creating a loop.")
	}
	session := sessions[0]
	if said := p.kit.RunBy(session, nil); said != "" {
		return p.hub.Fail(said + " Add a loop to a session in this terminal, or clone this loop.")
	}
	fields := []cards.Field{
		{ID: "kind", Label: "Kind", Kind: cards.FieldChoice, Value: kindLoop, Choices: []cards.Choice{
			{Value: kindLoop, Label: "Loop"}, {Value: kindHeartbeat, Label: "Heartbeat"}},
			Help: "A loop repeats the task. A heartbeat runs it when the session is idle."},
		{ID: "prompt", Label: "Prompt", Required: true, Help: "Task for the agent at each wakeup, or a slash command."},
		{ID: "every", Label: "Every", Help: "Interval between wakeups. Required for a heartbeat."},
		{ID: "times", Label: "Runs", Kind: cards.FieldNumber, More: true, Help: "Stop the loop after this many wakeups.",
			Check: wholeNumber},
		{ID: "until", Label: "Until", More: true, Help: "Stop when the judge determines this condition is met."},
		{ID: "later", Label: "Start later", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Wait one interval before the first wakeup of a loop instead of running it once the session is idle."},
		{ID: "forever", Label: "No run limit", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Keep a loop running until it is stopped instead of pausing at the default run limit."},
		{ID: "writable", Label: "Writable folders", Path: cards.PathFolder, Served: true, More: true,
			Help: "Folders separated by " + string(os.PathListSeparator) + "."},
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New loop",
		Intro:  []string{"It runs in the focused session, " + session + "."},
		Fields: fields,
		Submit: "Set",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			// Field validation already confirmed times is empty or a non-negative integer.
			times, _ := strconv.Atoi(strings.TrimSpace(values["times"]))
			every, prompt := strings.TrimSpace(values["every"]), strings.TrimSpace(values["prompt"])
			p.hub.Busy("Scheduling task...")
			// Prevent duplicate submissions while keeping entered values if creation fails.
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				set, err := p.setLoop(session, values, every, prompt, times)
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(set.GetMessage()), p.load(nil))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// folders opens the form to replace the unattended writable folders for loop without changing its schedule or run count.
func (p *page) folders(loop *loopsv1.Loop) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Writable folders",
		Intro: []string{"Folders where " + loop.GetKind() + " wakeups for " + strs.Line(named(loop)) +
			" can write without asking. The schedule and run count remain unchanged."},
		Fields: []cards.Field{{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(loop.GetWritable()),
			Path: cards.PathFolder, Served: true, Adding: "Add a folder", Help: "Leave it empty to use the profile's writable folders."}},
		Submit: "Save",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			p.hub.Busy("Saving folders...")
			// Prevent duplicate submissions while keeping entered values if the change fails.
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				set, err := p.service.SetWritable(p.kit.Env.Ctx, &loopsv1.SetWritableRequest{Profile: p.profile, Session: loop.GetSession(),
					Kind: loop.GetKind(), Writable: cards.ItemsOf(values["writable"])})
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(set.GetMessage()), p.load(nil))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// wholeNumber validates that text is empty or a non-negative integer.
func wholeNumber(text string) string {
	if text = strings.TrimSpace(text); text == "" {
		return ""
	}
	if n, err := strconv.Atoi(text); err != nil || n < 0 {
		return "not a whole number"
	}
	return ""
}

// setLoop submits a SetLoop or SetHeartbeat RPC off the UI goroutine.
func (p *page) setLoop(session string, values map[string]string, every, prompt string, times int) (*loopsv1.ChangeResponse, error) {
	if values["kind"] == kindHeartbeat {
		return p.service.SetHeartbeat(p.kit.Env.Ctx, &loopsv1.SetHeartbeatRequest{Profile: p.profile, Session: session, Every: every,
			Prompt: prompt, Writable: filepath.SplitList(values["writable"])})
	}
	return p.service.SetLoop(p.kit.Env.Ctx, &loopsv1.SetLoopRequest{Profile: p.profile, Session: session, Every: every, Prompt: prompt,
		Times: int32(times), Until: strings.TrimSpace(values["until"]), Writable: filepath.SplitList(values["writable"]),
		Later: values["later"] == "true", Forever: values["forever"] == "true"})
}
