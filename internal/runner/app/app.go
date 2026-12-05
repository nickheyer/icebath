package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the runs, and the keymap context of its list
const (
	Screen      = "runs"
	runsContext = "runs"
)

// How often the list of runs is read again while it is shown
const refresh = 2 * time.Second

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := runnerv1connect.NewRunnerServiceClient(conn)
	// Places the picker read last, which say the address it shows in words
	known := Places{}
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAutomation,
		Order: 60,
		Title: "Runs",
		Short: "Monitor and stop unattended runs",
		Slash: []string{"runs"},
		Usage: "[@profile]",
		Where: map[string]string{runsContext: "runs"},
		Actions: []keys.Action{{ID: "runs.clone", Context: runsContext, Label: "clone",
			Doc: "Duplicate this run's session in the current terminal", Default: []string{"ctrl+t"}}},
		Pickers: map[string]tui.Picker{runnerconfig.PickDeliver: {
			Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
				return (&picker{kit: kit, hub: hub, service: service, ask: ask, known: known}).open()
			},
			Shown: func(ask tui.Ask) string {
				value, _ := tui.Held(ask.Values[ask.Key])
				return known.Said(value)
			},
		}},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&runs{kit: kit, service: service, profile: name}).open()
		},
	}, servicesScreen(service, serverv1connect.NewServerServiceClient(conn))}
}

// Titles of the places results are delivered to, by the kind an address starts with, as the targets the runner host has name them
type Places map[string]string

// Takes in the titles of the targets
func (p Places) learn(targets []*runnerv1.Target) {
	for _, target := range targets {
		p[strings.ToLower(target.GetKind())] = target.GetTitle()
	}
}

// Places of the profile the runner host delivers to, read off the UI loop
func ReadPlaces(ctx context.Context, service runnerv1connect.RunnerServiceClient, profile string) (Places, error) {
	listed, err := service.Targets(ctx, &runnerv1.TargetsRequest{Profile: profile})
	if err != nil {
		return nil, err
	}
	places := Places{}
	places.learn(listed.GetTargets())
	return places, nil
}

// Said returns delivery addresses in words, one by one from a comma list: each destination's title with the address's target there, and an
// unknown kind of address written unchanged.
func (p Places) Said(addresses string) string {
	var words []string
	for _, address := range runner.Split(addresses) {
		kind, rest, _ := strings.Cut(address, ":")
		title, known := p[strings.ToLower(kind)]
		switch {
		case address == runner.Local:
			words = append(words, "Nowhere")
		case address == runner.FromOrigin:
			words = append(words, "Origin")
		case !known:
			words = append(words, address)
		case rest == "":
			words = append(words, title)
		default:
			words = append(words, title+" "+rest)
		}
	}
	if len(words) == 0 {
		return "Nowhere"
	}
	return strings.Join(words, ", ")
}

// runs is one profile's list of runs, read again while it is shown.
type runs struct {
	kit     *tui.Kit
	service runnerv1connect.RunnerServiceClient
	// Profile the list was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// The runs as last read, those going on first, and how many are going on
	listed *runnerv1.ListResponse
	rows   []*runnerv1.Run
	live   int
	loaded bool
	err    error
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of the times the runs read changed, and the rows of the list as last made from them
	gen      int
	table    table
	watching bool
	// reading is the number of the busy note that shows while the user waits for a read, and zero while no one waits
	reading int
	// Places the runs deliver to, which say their addresses in words, read with the first list
	places Places
	// Attempts of the runs as the ledger keeps them, by run, newest first, read with each list
	attempts map[string][]*runnerv1.Attempt
	history  *runnerv1.AttemptsResponse
}

// Results of the run that were given up or may not have arrived, which a user may send again
func again(run *runnerv1.Run) []*runnerv1.Sending {
	var out []*runnerv1.Sending
	for _, sent := range run.GetSent() {
		if sent.GetId() != "" && !sent.GetDelivered() && (sent.GetUnknown() || sent.GetNext() == nil && sent.GetHeld() == "") {
			out = append(out, sent)
		}
	}
	return out
}

// Results of the run waiting to be delivered, which a user may drop
func waiting(run *runnerv1.Run) []*runnerv1.Sending {
	var out []*runnerv1.Sending
	for _, sent := range run.GetSent() {
		if sent.GetId() != "" && !sent.GetDelivered() && !sent.GetUnknown() && (sent.GetNext() != nil || sent.GetHeld() != "") {
			out = append(out, sent)
		}
	}
	return out
}

// Rows of a list as last made and what they were made from: the generation of what they show and the look. Rows that tell how long ago
// something was are made again once a second. Rows made again that read as before are handed back as the rows made before, so the list
// finds nothing changed, until the minute turns, when they go again so the lines under the list that tell the time are asked for again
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

func (r *runs) open() tea.Cmd {
	t := r.kit.Env.Theme
	r.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Runs",
		Glyph:   t.Glyphs.Jobs,
		Key:     Screen,
		Context: runsContext,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		// The rows are made again only once the runs, what the server runs or the look changed, and once a second for how long each has run,
		// the very rows handed back while they read the same
		Rows: func() [][]string {
			return r.table.of(r.gen+int(r.kit.SessionsVersion()), r.kit.Env.Theme.ID(), true, func() [][]string {
				rows := make([][]string, len(r.rows))
				for i, run := range r.rows {
					rows[i] = r.cells(run)
				}
				return rows
			})
		},
		Group: func(i int) string {
			if i < r.live {
				return "In progress"
			}
			return "Ended"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(r.rows) {
				return nil
			}
			return r.detail(r.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(r.rows) {
				return nil
			}
			return r.facts(r.rows[i])
		},
		Empty: func() string {
			if !r.loaded {
				// The spinner along the bottom shows the first read
				return ""
			}
			return tui.Waiting(r.loaded, r.err, "No runs yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return r.watch() },
		Free:    map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(r.rows) {
				return nil
			}
			var out []wm.Hint
			switch {
			case r.rows[i].GetSession() == "":
			case r.runBy(r.rows[i]) != "":
				out = append(out, wm.Hint{Action: "hub.use", Label: "view"}, wm.Hint{Action: "runs.clone"})
			default:
				out = append(out, wm.Hint{Action: "hub.use", Label: "open"}, wm.Hint{Action: "runs.clone"})
			}
			switch {
			case i < r.live:
				out = append(out, wm.Hint{Action: "hub.remove", Label: "stop"})
			case len(waiting(r.rows[i])) > 0:
				out = append(out, wm.Hint{Action: "hub.remove", Label: "clear"})
			}
			if len(again(r.rows[i])) > 0 {
				out = append(out, wm.Hint{Action: "hub.edit", Label: "resend"})
			}
			return out
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if session := r.rows[i].GetSession(); session != "" {
					return tea.Batch(r.hub.Leave(), r.kit.OpenSession(r.profile, session))
				}
				return nil
			},
			"runs.clone": func(_ *cards.List, i int) tea.Cmd {
				if session := r.rows[i].GetSession(); session != "" {
					return tea.Batch(r.hub.Leave(), r.kit.CloneSession(r.profile, session))
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				run := r.rows[i]
				if i >= r.live {
					if held := waiting(run); len(held) > 0 {
						l.Confirm(cards.Question{Text: "Drop the results of " + title(run) + " waiting to be delivered? They are never sent.",
							Verb: "Drop"}, func() tea.Cmd { return r.settle(run, held, false) })
					}
					return nil
				}
				l.Confirm(cards.Question{Text: "Stop " + title(run) + "?", Verb: "Stop"}, func() tea.Cmd { return r.stop(run) })
				return nil
			},
			"hub.edit": func(l *cards.List, i int) tea.Cmd {
				run := r.rows[i]
				if sent := again(run); len(sent) > 0 {
					l.Confirm(cards.Question{Text: "Send the results of " + title(run) + " again? A place that already has one may get it twice.",
						Verb: "Send"}, func() tea.Cmd { return r.settle(run, sent, true) })
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				r.reading = r.hub.Busy("Reading the runs...")
				return r.load()
			},
		},
	})
	r.list.ToggleDetail()
	hub, cmd := r.kit.Show(Screen, r.list)
	r.hub = hub
	// Who runs each session follows what the server runs while the list shows
	unwatch := r.kit.WatchSessions(func() tea.Cmd { return r.kit.WM.Touch(r.hub) })
	r.hub.OnClose(func() tea.Cmd {
		unwatch()
		return nil
	})
	r.reading = r.hub.Busy("Reading the runs...")
	return tea.Batch(cmd, r.load(), r.watch())
}

func title(run *runnerv1.Run) string {
	return cmp.Or(run.GetTitle(), run.GetSourceTitle(), run.GetSource())
}

// Who runs the session of the run when this terminal may not write it, empty when it may: a run going on in another icebath of this
// computer is that icebath's
func (r *runs) runBy(run *runnerv1.Run) string {
	var owner *tui.Owner
	if run.GetElsewhere() && run.GetState() == runner.Running {
		owner = &tui.Owner{Process: "elsewhere"}
	}
	return r.kit.RunBy(run.GetSession(), owner)
}

// cells returns a run's row cells: the run, what started it, and its status.
func (r *runs) cells(run *runnerv1.Run) []string {
	t := r.kit.Env.Theme
	source := render.Dim(cmp.Or(run.GetSourceTitle(), run.GetSource()), t)
	switch run.GetState() {
	case runner.Waiting:
		return []string{title(run), source, render.Dim("Waiting for a free place", t)}
	case runner.Running:
		since := strs.Span(time.Since(run.GetStarted().AsTime()).Truncate(time.Second))
		if run.GetElsewhere() {
			return []string{title(run), source, render.Cool("Running for "+since+" in another icebath", t)}
		}
		return []string{title(run), source, render.Cool("Running for "+since, t)}
	case runner.Left:
		return []string{title(run), source, render.Warm("Cut off, waiting to be taken up", t)}
	case runner.Failed:
		return []string{title(run), source, render.Warm("Failed "+render.Relative(run.GetEnded().AsTime()), t)}
	case runner.Stopped:
		return []string{title(run), source, render.Dim("Stopped "+render.Relative(run.GetEnded().AsTime()), t)}
	case runner.Interrupted:
		return []string{title(run), source, render.Warm("Cut off "+render.Relative(run.GetEnded().AsTime()), t)}
	}
	state := render.Good("Done "+render.Relative(run.GetEnded().AsTime()), t)
	for _, sent := range run.GetSent() {
		switch {
		case sent.GetDelivered():
		case sent.GetUnknown():
			state = render.Warm("May not have arrived", t)
		case sent.GetHeld() != "":
			state = render.Dim("Waiting to be delivered", t)
		case sent.GetNext() != nil:
			state = render.Warm("Sending again "+render.Relative(sent.GetNext().AsTime()), t)
		default:
			state = render.Warm("Not delivered", t)
		}
	}
	return []string{title(run), source, state}
}

// facts returns a run's labeled values: when it started, its attempt, where it delivers, and each earlier attempt when there were several.
func (r *runs) facts(run *runnerv1.Run) []render.Fact {
	attempt, deliver := "", ""
	if run.GetAttempt() > 1 {
		attempt = strs.Ordinal(int(run.GetAttempt()))
	}
	if run.GetDeliver() != "" {
		deliver = r.places.Said(run.GetDeliver())
	}
	facts := []render.Fact{{Label: "Started", Value: render.Relative(run.GetStarted().AsTime())}, {Label: "Attempt", Value: attempt},
		{Label: "Delivers to", Value: deliver}}
	// The ledger keeps each attempt, which shows when there was more than one
	if attempts := r.attempts[run.GetId()]; len(attempts) > 1 {
		for _, a := range slices.Backward(attempts) {
			said := strs.Capital(a.GetStatus()) + " " + render.Relative(a.GetClaimed().AsTime())
			if a.GetError() != "" {
				said += ". " + strs.Full(a.GetError())
			}
			facts = append(facts, render.Fact{Label: fmt.Sprintf("Attempt %d", a.GetNumber()), Value: said})
		}
	}
	return facts
}

// detail returns the lines under the list about a run: whether you can view its session, its failure, and its deliveries that did not go
// through on the first try.
func (r *runs) detail(run *runnerv1.Run) []string {
	t := r.kit.Env.Theme
	var lines []string
	if said := r.runBy(run); said != "" && run.GetSession() != "" {
		lines = append(lines, render.Warm(said+" You can view it or clone it.", t))
	}
	if failure := run.GetFailure(); failure != "" {
		lines = append(lines, render.Warm(strs.Full(failure), t))
	}
	for _, sent := range run.GetSent() {
		place := r.places.Said(sent.GetAddress())
		switch {
		case sent.GetUnknown():
			lines = append(lines, render.Warm(fmt.Sprintf("Whether it reached %s is not known. %s", place, strs.Full(sent.GetError())), t))
		case sent.GetHeld() != "":
			lines = append(lines, render.Dim(fmt.Sprintf("Waiting to be delivered to %s. %s", place, strs.Full(sent.GetHeld())), t))
		case sent.GetDelivered() && sent.GetTries() > 1:
			lines = append(lines, render.Dim(fmt.Sprintf("Delivered to %s on try %d.", place, sent.GetTries()), t))
		case sent.GetDelivered():
		case sent.GetNext() != nil:
			lines = append(lines, render.Warm(fmt.Sprintf("Try %d to %s failed. %s It goes again %s.", sent.GetTries(), place,
				strs.Full(sent.GetError()), render.Relative(sent.GetNext().AsTime())), t))
		default:
			lines = append(lines, render.Warm(fmt.Sprintf("Not delivered to %s after %s. %s", place, strs.Count(int(sent.GetTries()), "try"),
				strs.Full(sent.GetError())), t))
		}
	}
	if reply := strings.TrimSpace(run.GetReply()); reply != "" {
		lines = append(append(lines, ""), strings.Split(reply, "\n")...)
	}
	return lines
}

// Reads the runs again. A read that answers after one asked later is dropped, and one that answers the runs the list holds changes nothing
func (r *runs) load() tea.Cmd {
	read := r.places == nil
	r.asked++
	at := r.asked
	before, told := r.listed, r.history
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		listed, err := r.service.List(r.kit.Env.Ctx, &runnerv1.ListRequest{Profile: r.profile})
		// The attempts of the runs, which a ledger that can't be read leaves out without hiding the runs
		history, failed := r.service.Attempts(r.kit.Env.Ctx, &runnerv1.AttemptsRequest{Profile: r.profile, Kind: runner.KindRun, Limit: 500})
		if failed != nil {
			history = told
		}
		// Whether the runs read are those the list held as the read was asked, told here, off the UI loop
		same := err == nil && before != nil && proto.Equal(listed, before) && proto.Equal(history, told)
		var places Places
		if read && err == nil {
			// Places that could not be read leave the addresses as they are, read again with the next list, and never hide the runs
			places, _ = ReadPlaces(r.kit.Env.Ctx, r.service, r.profile)
		}
		return func() tea.Cmd {
			if at <= r.heard {
				return nil
			}
			r.heard = at
			// The runs read before stay, and a failed read raises a toast when the failure is new or the user waits on the read
			var note tea.Cmd
			if err != nil && (r.reading != 0 || r.err == nil || tui.Reason(err) != tui.Reason(r.err)) {
				note = r.hub.Fail(tui.Reason(err))
			}
			r.hub.Over(r.reading)
			r.reading = 0
			changed := err != nil || r.err != nil || !same || r.listed != before || places != nil
			r.loaded, r.err = true, err
			if places != nil {
				r.places = places
			}
			if err == nil && changed {
				r.listed = listed
				r.rows = append(append([]*runnerv1.Run{}, listed.GetLive()...), listed.GetRecent()...)
				r.live = len(listed.GetLive())
				r.history, r.attempts = history, map[string][]*runnerv1.Attempt{}
				for _, a := range history.GetAttempts() {
					r.attempts[a.GetRun()] = append(r.attempts[a.GetRun()], a)
				}
				r.gen++
			}
			if changed {
				r.list.Refresh()
			}
			return note
		}
	})
}

// Reads the runs again every little while, while the list is in view. It stops once the list left the screen, and the list coming back
// into view starts it again. Only the tick ends the chain and lets the flag go, so a list that leaves and comes back before the tick wakes
// keeps the one chain
func (r *runs) watch() tea.Cmd {
	if r.watching {
		return nil
	}
	r.watching = true
	return r.tick()
}

func (r *runs) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !r.hub.Shown():
				r.watching = false
				return nil
			case r.hub.Waiting():
				return r.tick()
			}
			return tea.Batch(r.load(), r.tick())
		}
	})
}

// Sends the results again, or drops them, as the user asked, saying what was done
func (r *runs) settle(run *runnerv1.Run, sent []*runnerv1.Sending, resend bool) tea.Cmd {
	verb := "Dropping"
	if resend {
		verb = "Sending again"
	}
	r.hub.Busy(verb + " the results of " + title(run) + "...")
	return tui.Call(r.hub, func() (string, error) {
		var done string
		for _, sending := range sent {
			if resend {
				answer, err := r.service.Resend(r.kit.Env.Ctx, &runnerv1.ResendRequest{Profile: r.profile, Id: sending.GetId()})
				if err != nil {
					return "", err
				}
				done = answer.GetDone()
				continue
			}
			answer, err := r.service.Drop(r.kit.Env.Ctx, &runnerv1.DropRequest{Profile: r.profile, Id: sending.GetId()})
			if err != nil {
				return "", err
			}
			done = answer.GetDone()
		}
		return done, nil
	}, func(done string) tea.Cmd {
		return tea.Batch(r.hub.Done(done), r.load())
	})
}

func (r *runs) stop(run *runnerv1.Run) tea.Cmd {
	r.hub.Busy("Stopping " + title(run) + "...")
	return tui.Call(r.hub, func() (*runnerv1.CancelResponse, error) {
		return r.service.Cancel(r.kit.Env.Ctx, &runnerv1.CancelRequest{Profile: r.profile, Id: run.GetId()})
	}, func(*runnerv1.CancelResponse) tea.Cmd {
		note := "Stopping " + title(run) + "."
		switch {
		case run.GetState() == runner.Left:
			note = title(run) + " is never taken up again. Its icebath ended before it did, so it ends as cut off."
		case run.GetElsewhere():
			note = "Asked the icebath that runs " + title(run) + " to stop it, which it does within a few seconds."
		}
		return tea.Batch(r.hub.Done(note), r.load())
	})
}

// The picker of a delivery address: where it was made, saved only, a place of a target, or the addresses typed for several at once
type picker struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service runnerv1connect.RunnerServiceClient
	ask     tui.Ask
	// Places of every screen, which learn the titles of the targets the picker reads
	known Places
}

func (p *picker) current() string {
	var value string
	yaml.Unmarshal([]byte(p.ask.Values[p.ask.Key]), &value)
	return value
}

func (p *picker) open() tea.Cmd {
	p.hub.Busy("Reading the places to deliver to...")
	return tui.Call(p.hub, func() (*runnerv1.TargetsResponse, error) {
		return p.service.Targets(p.kit.Env.Ctx, &runnerv1.TargetsRequest{Profile: p.ask.Profile})
	}, func(listed *runnerv1.TargetsResponse) tea.Cmd {
		p.hub.Quiet()
		p.known.learn(listed.GetTargets())
		choices := []tui.Choice{
			{ID: runner.FromOrigin, Title: "Origin", Detail: "The session it was set up from"},
			{ID: runner.Local, Title: "Nowhere", Detail: "Kept with its runs, sent nowhere"}}
		targets := map[string]*runnerv1.Target{}
		for _, target := range listed.GetTargets() {
			targets[target.GetKind()] = target
			choices = append(choices, tui.Choice{ID: target.GetKind(), Title: target.GetTitle(), Detail: target.GetAbout(), Group: "Places"})
		}
		choices = append(choices, tui.Choice{ID: "typed", Title: "Several", Detail: "Addresses split by commas",
			Group: "Places"})
		current := p.current()
		marked := current
		if kind, _, ok := strings.Cut(current, ":"); ok {
			marked = kind
		}
		if strings.Contains(current, ",") {
			marked = "typed"
		}
		return p.kit.PickAsked(p.hub, p.ask, cmp.Or(p.ask.Title, "Deliver to"), p.ask.Intro, cmp.Or(p.ask.Verb, "Choose"), choices, marked,
			func(choice tui.Choice) tea.Cmd {
				target := targets[choice.ID]
				switch {
				case choice.ID == "typed":
					return p.typed(current)
				case target != nil && target.GetRest() != "":
					return p.rest(target, current)
				}
				return p.done(choice.ID)
			})
	})
}

// Asks what of the target's kind to deliver to
func (p *picker) rest(target *runnerv1.Target, current string) tea.Cmd {
	_, rest, _ := strings.Cut(current, ":")
	field := cards.Field{ID: "rest", Label: target.GetTitle(), Help: strs.Full("The " + target.GetRest()), Value: rest, Required: true}
	return p.kit.Ask(p.hub, target.GetTitle(), field, "Choose", func(text string) tea.Cmd {
		return p.checked(target.GetKind() + ":" + strings.TrimSpace(text))
	})
}

// Asks the addresses as typed, a comma list
func (p *picker) typed(current string) tea.Cmd {
	field := cards.Field{ID: "addresses", Label: "Addresses", Value: current, Required: true,
		Help: "Places split by commas."}
	return p.kit.Ask(p.hub, "Deliver to", field, "Choose", func(text string) tea.Cmd { return p.checked(strings.TrimSpace(text)) })
}

// Hands the address back once the server finds nothing wrong with it
func (p *picker) checked(address string) tea.Cmd {
	p.hub.Busy("Checking the place...")
	return tui.Call(p.hub, func() (*runnerv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &runnerv1.CheckRequest{Profile: p.ask.Profile, Addresses: address})
	}, func(checked *runnerv1.CheckResponse) tea.Cmd {
		if problem := checked.GetProblem(); problem != "" {
			return p.hub.Fail(strs.Full(problem))
		}
		p.hub.Quiet()
		return p.done(address)
	})
}

func (p *picker) done(address string) tea.Cmd {
	value, _ := yaml.Marshal(address)
	return p.ask.Done(map[string]string{p.ask.Key: strings.TrimSpace(string(value))})
}
