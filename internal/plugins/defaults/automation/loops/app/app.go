// Loops screen: every loop and heartbeat in the profile's sessions with its state, adding a loop or heartbeat to the front session,
// pausing, resuming and stopping each, and opening its session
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

// Screen ID for the loops
const Screen = "loops"

const loopsContext = "loops"

// How often the loops are read again while the screen is shown
const refresh = 3 * time.Second

// Kinds of what comes back to a session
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

// Loops list for one profile, read again while it is shown
type page struct {
	kit     *tui.Kit
	service loopsv1connect.LoopsServiceClient
	// Profile chosen when the list opened. Empty means the profile in use
	profile string
	hub     *cards.Hub
	list    *cards.List
	// The loops as last read, and each of them
	listed *loopsv1.ListResponse
	loops  []*loopsv1.Loop
	loaded bool
	err    error
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// How many times the loops read changed, and the list rows as last made from them
	gen      int
	table    table
	watching bool
	// The note along the bottom says the loops are being read, which it stops saying once they are
	reading bool
}

// Last rows made for a list and their sources: the generation they show and the look. Rows that tell how long ago something was are made
// again once a second. Rows made again that read the same as before are returned as the earlier slice, so the list finds nothing changed,
// until the minute turns, when the new rows go out so the lines under the list that tell the time are asked for again
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// The rows, made by build only once the generation or the look changed since they were last made or, for rows that follow the clock, a
// second went by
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
		// The rows are made again only once the loops or the look changed, and once a second for when each comes back next. Rows that read
		// the same as before come back as the very same slice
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
				// The hub's foot shows the first read's spinner.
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
			return append(hints, wm.Hint{Action: "hub.remove", Label: "stop"}, add)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(p.hub.Leave(), p.kit.OpenSession(p.profile, p.loops[i].GetSession()))
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return p.add() },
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
				l.Confirm(cards.Question{Text: "Stop the " + loop.GetKind() + " of " + named(loop) + "?", Verb: "Stop", Deletes: true},
					func() tea.Cmd { return p.change(loop, "Stopping...", p.service.Stop) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the loops...")
				p.reading = true
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the loops...")
	p.reading = true
	var then func() tea.Cmd
	if strings.TrimSpace(argument) == "add" {
		then = p.add
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// A loop's session in a user's words
func named(loop *loopsv1.Loop) string {
	return cmp.Or(loop.GetTitle(), "the session "+loop.GetSession())
}

// Time of a stamp, zero when the stamp is nil
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// Cells for a row: the kind, the prompt, the cadence and the state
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
	case loop.GetNext() != nil:
		state = render.Good(t.Glyphs.Active+" Next "+strs.Relative(timeOf(loop.GetNext())), t)
	default:
		state = render.Good(t.Glyphs.Active+" On", t)
	}
	return []string{kind, strs.Line(loop.GetPrompt()), render.Dim(loop.GetCadence(), t), state}
}

// detail returns the lines under the list about a loop: why it stopped, then its full prompt a block apart. Its facts follow.
func (p *page) detail(loop *loopsv1.Loop) []string {
	var reason []string
	if loop.GetReason() != "" {
		reason = []string{render.Warm(strs.Full(loop.GetReason()), p.kit.Env.Theme)}
	}
	return render.Blocks(reason, strings.Split(render.Untab(loop.GetPrompt()), "\n"))
}

// loopFacts returns a loop's labeled values: its wakeups, its last wakeup and the condition that ends it.
func loopFacts(loop *loopsv1.Loop) []render.Fact {
	runs := strs.Count(int(loop.GetRuns()), "wakeup")
	if loop.GetTimes() > 0 {
		runs = strconv.Itoa(int(loop.GetRuns())) + " of " + strs.Count(int(loop.GetTimes()), "wakeup")
	}
	last := ""
	if at := timeOf(loop.GetLast()); !at.IsZero() {
		last = strs.Relative(at)
	}
	return []render.Fact{{Label: "Wakeups", Value: runs}, {Label: "Last", Value: last}, {Label: "Ends when", Value: loop.GetUntil()}}
}

// load reads the loops again, then runs then. A read that answers after a later read was asked is dropped, and a read that returns
// unchanged loops changes nothing. A failed read raises its reason once as a toast: a read the user asked for, or the first
// failure after a good read, so the watch's reads do not repeat it.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	before := p.listed
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &loopsv1.ListRequest{Profile: p.profile})
		// Whether the loops read equal the loops shown when the read was asked, compared here, off the UI loop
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

// Reads the loops again every little while, while the screen is shown. It stops once the list left the screen, and the list coming back
// into view starts it again. Only the tick ends the chain and clears the flag, so a list that leaves and comes back before the tick wakes
// keeps a single chain
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(nil), p.tick())
		}
	})
}

// Pauses, resumes or stops a loop through the given call, showing busy meanwhile and then the outcome
func (p *page) change(loop *loopsv1.Loop, busy string,
	call func(context.Context, *loopsv1.LoopRequest) (*loopsv1.ChangeResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, func() (*loopsv1.ChangeResponse, error) {
		return call(p.kit.Env.Ctx, &loopsv1.LoopRequest{Profile: p.profile, Session: loop.GetSession(), Kind: loop.GetKind()})
	}, func(changed *loopsv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// Adds a loop or a heartbeat to the front session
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
		{ID: "writable", Label: "Writable folders", Path: cards.PathFolder, More: true,
			Help: "Folders separated by " + string(os.PathListSeparator) + "."},
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New loop",
		Intro:  []string{"It runs in the focused session, " + session + "."},
		Fields: fields,
		Submit: "Set",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			// The field's check passed, so the text is empty or a whole number.
			times, _ := strconv.Atoi(strings.TrimSpace(values["times"]))
			every, prompt := strings.TrimSpace(values["every"]), strings.TrimSpace(values["prompt"])
			p.hub.Busy("Scheduling task...")
			// The form refuses a second send until the answer comes, and keeps the typed values when the loop is refused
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

// wholeNumber returns a field's problem when its text is neither empty nor a whole number.
func wholeNumber(text string) string {
	if text = strings.TrimSpace(text); text == "" {
		return ""
	}
	if n, err := strconv.Atoi(text); err != nil || n < 0 {
		return "not a whole number"
	}
	return ""
}

// Sets the loop or the heartbeat the form of a new one asks for on the session, off the UI loop
func (p *page) setLoop(session string, values map[string]string, every, prompt string, times int) (*loopsv1.ChangeResponse, error) {
	if values["kind"] == kindHeartbeat {
		return p.service.SetHeartbeat(p.kit.Env.Ctx, &loopsv1.SetHeartbeatRequest{Profile: p.profile, Session: session, Every: every,
			Prompt: prompt, Writable: filepath.SplitList(values["writable"])})
	}
	return p.service.SetLoop(p.kit.Env.Ctx, &loopsv1.SetLoopRequest{Profile: p.profile, Session: session, Every: every, Prompt: prompt,
		Times: int32(times), Until: strings.TrimSpace(values["until"]), Writable: filepath.SplitList(values["writable"])})
}
