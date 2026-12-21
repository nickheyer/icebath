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
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Runs screen identifier, and runsContext is its keymap context.
const (
	Screen      = "runs"
	runsContext = "runs"
)

// refresh is the polling interval while the Runs screen is visible.
const refresh = 2 * time.Second

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := runnerv1connect.NewRunnerServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	// known caches target titles from picker reads so delivery addresses display human-readable names.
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
				return (&picker{kit: kit, hub: hub, service: service, settings: settings, ask: ask, known: known}).open()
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

// Places maps lowercase delivery target kinds to their display titles.
type Places map[string]string

// learn records the display title for each target kind.
func (p Places) learn(targets []*runnerv1.Target) {
	for _, target := range targets {
		p[strings.ToLower(target.GetKind())] = target.GetTitle()
	}
}

// ReadPlaces fetches available delivery targets for profile from the runner service. Callers must invoke this off the UI loop.
func ReadPlaces(ctx context.Context, service runnerv1connect.RunnerServiceClient, profile string) (Places, error) {
	listed, err := service.Targets(ctx, &runnerv1.TargetsRequest{Profile: profile})
	if err != nil {
		return nil, err
	}
	places := Places{}
	places.learn(listed.GetTargets())
	return places, nil
}

// Said formats a comma-separated list of delivery addresses into human-readable labels safe for single-line display.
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
			words = append(words, plain(address))
		case rest == "":
			words = append(words, plain(title))
		default:
			words = append(words, plain(title)+" "+plain(rest))
		}
	}
	if len(words) == 0 {
		return "Nowhere"
	}
	return strings.Join(words, ", ")
}

// runs manages the Runs list screen state for a profile.
type runs struct {
	kit     *tui.Kit
	service runnerv1connect.RunnerServiceClient
	// profile is the target profile (empty selects the active profile).
	profile string
	hub     *cards.Hub
	list    *cards.List
	// listed and rows store the latest run snapshot (active runs first), and live is the active run count.
	listed *runnerv1.ListResponse
	rows   []*runnerv1.Run
	live   int
	loaded bool
	err    error
	// asked and heard sequence async loads so stale responses are discarded.
	asked, heard int
	// gen tracks data updates, and table caches rendered row cells across redraws.
	gen      int
	table    table
	watching bool
	// reading stores the active busy spinner ID during a manual refresh, or zero when idle.
	reading int
	// places caches delivery target titles for formatting addresses.
	places Places
	// attempts maps run IDs to ledger attempts, newest first.
	attempts map[string][]*runnerv1.Attempt
	history  *runnerv1.AttemptsResponse
}

// again returns failed or unconfirmed deliveries that can be retried.
func again(run *runnerv1.Run) []*runnerv1.Sending {
	var out []*runnerv1.Sending
	for _, sent := range run.GetSent() {
		if sent.GetId() != "" && !sent.GetDelivered() && (sent.GetUnknown() || sent.GetNext() == nil && sent.GetHeld() == "") {
			out = append(out, sent)
		}
	}
	return out
}

// waiting returns pending deliveries that can be dropped.
func waiting(run *runnerv1.Run) []*runnerv1.Sending {
	var out []*runnerv1.Sending
	for _, sent := range run.GetSent() {
		if sent.GetId() != "" && !sent.GetDelivered() && !sent.GetUnknown() && (sent.GetNext() != nil || sent.GetHeld() != "") {
			out = append(out, sent)
		}
	}
	return out
}

// table caches rendered row cells by data generation, theme, and 1-second/minute boundaries so unchanged rows keep the same slice identity.
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// of returns cached rows when generation, theme, and clock intervals are unchanged, rebuilding otherwise.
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
		// Rebuild rows when data, session state, or theme changes, and every second for elapsed timestamps.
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
				// Bottom spinner covers the initial load.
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
						l.Confirm(cards.Question{Text: "Drop pending deliveries for " + title(run) + "? They will not be sent.",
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
					l.Confirm(cards.Question{Text: "Resend deliveries for " + title(run) + "? Targets that already received a copy may receive a duplicate.",
						Verb: "Send"}, func() tea.Cmd { return r.settle(run, sent, true) })
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				r.reading = r.hub.Busy("Loading runs...")
				return r.load()
			},
		},
	})
	r.list.ToggleDetail()
	hub, cmd := r.kit.Show(Screen, r.list)
	r.hub = hub
	// Track server session ownership updates while the Runs screen is open.
	unwatch := r.kit.WatchSessions(func() tea.Cmd { return r.kit.WM.Touch(r.hub) })
	r.hub.OnClose(func() tea.Cmd {
		unwatch()
		return nil
	})
	r.reading = r.hub.Busy("Loading runs...")
	return tea.Batch(cmd, r.load(), r.watch())
}

// title returns the sanitized single-line display title for run.
func title(run *runnerv1.Run) string {
	return cmp.Or(plain(run.GetTitle()), plain(run.GetSourceTitle()), plain(run.GetSource()))
}

// drawable strips terminal escape sequences, control characters, bidi overrides, and hidden TAG characters while preserving line breaks.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns drawable text collapsed onto a single space-normalized line.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// runBy returns the owner label when another client or process owns the run's session, or empty if this terminal may write to it.
func (r *runs) runBy(run *runnerv1.Run) string {
	var owner *tui.Owner
	if run.GetElsewhere() && run.GetState() == runner.Running {
		owner = &tui.Owner{Process: "elsewhere"}
	}
	return r.kit.RunBy(run.GetSession(), owner)
}

// cells returns the list columns for run: title, source, and status.
func (r *runs) cells(run *runnerv1.Run) []string {
	t := r.kit.Env.Theme
	source := render.Dim(cmp.Or(plain(run.GetSourceTitle()), plain(run.GetSource())), t)
	switch run.GetState() {
	case runner.Waiting:
		return []string{title(run), source, render.Dim("Waiting for a slot", t)}
	case runner.Running:
		since := strs.Span(time.Since(run.GetStarted().AsTime()).Truncate(time.Second))
		if run.GetElsewhere() {
			return []string{title(run), source, render.Cool("Running for "+since+" in another process", t)}
		}
		return []string{title(run), source, render.Cool("Running for "+since, t)}
	case runner.Left:
		return []string{title(run), source, render.Warm("Interrupted, awaiting recovery", t)}
	case runner.Failed:
		return []string{title(run), source, render.Warm("Failed "+strs.Relative(run.GetEnded().AsTime()), t)}
	case runner.Stopped:
		return []string{title(run), source, render.Dim("Stopped "+strs.Relative(run.GetEnded().AsTime()), t)}
	case runner.Interrupted:
		return []string{title(run), source, render.Warm("Interrupted "+strs.Relative(run.GetEnded().AsTime()), t)}
	}
	state := render.Good("Done "+strs.Relative(run.GetEnded().AsTime()), t)
	for _, sent := range run.GetSent() {
		switch {
		case sent.GetDelivered():
		case sent.GetUnknown():
			state = render.Warm("Delivery unconfirmed", t)
		case sent.GetHeld() != "":
			state = render.Dim("Pending delivery", t)
		case sent.GetNext() != nil:
			state = render.Warm("Retrying "+strs.Relative(sent.GetNext().AsTime()), t)
		default:
			state = render.Warm("Not delivered", t)
		}
	}
	return []string{title(run), source, state}
}

// facts returns metadata facts for run: start time, attempt number, delivery targets, and prior attempt statuses.
func (r *runs) facts(run *runnerv1.Run) []render.Fact {
	attempt, deliver := "", ""
	if run.GetAttempt() > 1 {
		attempt = strs.Ordinal(int(run.GetAttempt()))
	}
	if run.GetDeliver() != "" {
		deliver = r.places.Said(run.GetDeliver())
	}
	facts := []render.Fact{{Label: "Started", Value: strs.Relative(run.GetStarted().AsTime())}, {Label: "Attempt", Value: attempt},
		{Label: "Delivers to", Value: deliver}}
	// Show per-attempt history when multiple attempts exist in the ledger.
	if attempts := r.attempts[run.GetId()]; len(attempts) > 1 {
		for _, a := range slices.Backward(attempts) {
			said := strs.Capital(plain(a.GetStatus())) + " " + strs.Relative(a.GetClaimed().AsTime())
			if failure := plain(a.GetError()); failure != "" {
				said += ". " + strs.Full(failure)
			}
			facts = append(facts, render.Fact{Label: fmt.Sprintf("Attempt %d", a.GetNumber()), Value: said})
		}
	}
	return facts
}

// detail returns detail lines for run: session ownership notice, failure reason, delivery statuses, and reply text.
func (r *runs) detail(run *runnerv1.Run) []string {
	t := r.kit.Env.Theme
	var lines []string
	// Only check session ownership when the run has an associated session.
	if run.GetSession() != "" {
		if said := plain(r.runBy(run)); said != "" {
			lines = append(lines, render.Warm(said+" You can view or clone it.", t))
		}
	}
	if failure := plain(run.GetFailure()); failure != "" {
		lines = append(lines, render.Warm(strs.Full(failure), t))
	}
	for _, sent := range run.GetSent() {
		// Sanitize untrusted delivery targets and error messages before rendering.
		place, failure := r.places.Said(sent.GetAddress()), strs.Full(plain(sent.GetError()))
		switch {
		case sent.GetUnknown():
			lines = append(lines, render.Warm(fmt.Sprintf("Delivery to %s is unconfirmed. %s", place, failure), t))
		case sent.GetHeld() != "":
			lines = append(lines, render.Dim(fmt.Sprintf("Waiting to deliver to %s. %s", place, strs.Full(plain(sent.GetHeld()))), t))
		case sent.GetDelivered() && sent.GetTries() > 1:
			lines = append(lines, render.Dim(fmt.Sprintf("Delivered to %s on try %d.", place, sent.GetTries()), t))
		case sent.GetDelivered():
		case sent.GetNext() != nil:
			lines = append(lines, render.Warm(fmt.Sprintf("Attempt %d to %s failed. %s Retrying %s.", sent.GetTries(), place, failure,
				strs.Relative(sent.GetNext().AsTime())), t))
		default:
			lines = append(lines, render.Warm(fmt.Sprintf("Delivery to %s failed after %s. %s", place, strs.Count(int(sent.GetTries()), "try"),
				failure), t))
		}
	}
	// Show the full sanitized reply with line breaks preserved.
	if reply := strings.TrimSpace(drawable(run.GetReply())); reply != "" {
		lines = append(append(lines, ""), strings.Split(reply, "\n")...)
	}
	return lines
}

// load fetches updated runs and attempts, ignoring out-of-order responses and skipping refreshes when nothing changed.
func (r *runs) load() tea.Cmd {
	read := r.places == nil
	r.asked++
	at := r.asked
	before, told := r.listed, r.history
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		listed, err := r.service.List(r.kit.Env.Ctx, &runnerv1.ListRequest{Profile: r.profile})
		// Preserve previously loaded attempts if the ledger query fails.
		history, failed := r.service.Attempts(r.kit.Env.Ctx, &runnerv1.AttemptsRequest{Profile: r.profile, Kind: runner.KindRun, Limit: 500})
		if failed != nil {
			history = told
		}
		// Compare protobuf responses off the UI loop to avoid unnecessary list refreshes.
		same := err == nil && before != nil && proto.Equal(listed, before) && proto.Equal(history, told)
		var places Places
		if read && err == nil {
			// Retain existing target titles if the Targets RPC fails, and retry on the next refresh.
			places, _ = ReadPlaces(r.kit.Env.Ctx, r.service, r.profile)
		}
		return func() tea.Cmd {
			if at <= r.heard {
				return nil
			}
			r.heard = at
			// Show a failure toast only for manual refreshes or when the error changes.
			var note tea.Cmd
			if err != nil && (r.reading != 0 || r.err == nil || lang.Reason(err) != lang.Reason(r.err)) {
				note = r.hub.Fail(lang.Reason(err))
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

// watch starts the background refresh loop while the Runs screen is visible, ensuring at most one active polling chain.
func (r *runs) watch() tea.Cmd {
	if r.watching {
		return nil
	}
	r.watching = true
	return r.tick()
}

func (r *runs) tick() tea.Cmd {
	return tui.After(r.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case !r.hub.Shown():
			r.watching = false
			return nil
		case r.hub.Waiting():
			return r.tick()
		}
		return tea.Batch(r.load(), r.tick())
	})
}

// settle resends or drops queued deliveries and reports the result.
func (r *runs) settle(run *runnerv1.Run, sent []*runnerv1.Sending, resend bool) tea.Cmd {
	verb := "Dropping pending deliveries"
	if resend {
		verb = "Resending deliveries"
	}
	r.hub.Busy(verb + " for " + title(run) + "...")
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
			note = title(run) + " will not be recovered. Its icebath process exited before it finished."
		case run.GetElsewhere():
			note = "Requested the icebath process running " + title(run) + " to stop it. It will stop within a few seconds."
		}
		return tea.Batch(r.hub.Done(note), r.load())
	})
}

// picker lets the user choose or enter delivery addresses for settings forms.
type picker struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service runnerv1connect.RunnerServiceClient
	// settings lists the delivery addresses a person can pick.
	settings configv1connect.ConfigServiceClient
	ask      tui.Ask
	// known updates the shared target title cache on each picker load.
	known Places
}

func (p *picker) current() string {
	var value string
	yaml.Unmarshal([]byte(p.ask.Values[p.ask.Key]), &value)
	return value
}

// offered is what the picker reads before it opens: the delivery targets, for their titles and the wording of what follows a colon,
// and the addresses a person can pick, which every client is given by the same list.
type offered struct {
	targets []*runnerv1.Target
	choices []*configv1.Option
}

func (p *picker) open() tea.Cmd {
	p.hub.Busy("Loading delivery targets...")
	return tui.Call(p.hub, func() (offered, error) {
		targets, err := p.service.Targets(p.kit.Env.Ctx, &runnerv1.TargetsRequest{Profile: p.ask.Profile})
		if err != nil {
			return offered{}, err
		}
		listed, err := p.settings.Options(p.kit.Env.Ctx, &configv1.OptionsRequest{Profile: p.ask.Profile, Picks: runnerconfig.PickDeliver})
		if err != nil {
			return offered{}, err
		}
		return offered{targets: targets.GetTargets(), choices: listed.GetOptions()}, nil
	}, func(read offered) tea.Cmd {
		p.hub.Quiet()
		p.known.learn(read.targets)
		targets := map[string]*runnerv1.Target{}
		for _, target := range read.targets {
			targets[target.GetKind()] = target
		}
		current := p.current()
		var choices []tui.Choice
		for _, option := range read.choices {
			choices = append(choices, tui.Choice{ID: option.GetValue(), Title: plain(option.GetTitle()), Detail: plain(option.GetDescription()),
				Group: plain(option.GetGroup())})
		}
		choices = append(choices, tui.Choice{ID: "typed", Title: "Several", Detail: "Comma-separated addresses", Group: "Places"})
		return p.kit.PickAsked(p.hub, p.ask, cmp.Or(p.ask.Title, "Deliver to"), p.ask.Intro, cmp.Or(p.ask.Verb, "Choose"), choices,
			marking(read.choices, current),
			func(choice tui.Choice) tea.Cmd {
				kind, open := strings.CutSuffix(choice.ID, ":")
				switch target := targets[kind]; {
				case choice.ID == "typed":
					return p.typed(current)
				case open && target != nil:
					return p.rest(target, current)
				}
				return p.checked(choice.ID)
			})
	})
}

// marking returns the choice the held delivery setting current marks: the listed address it is, else the listed address ending in
// ":" it completes, else "typed" for anything else held, a list of several addresses included, or nothing when nothing is held.
func marking(choices []*configv1.Option, current string) string {
	held := runner.Split(current)
	switch len(held) {
	case 0:
		return ""
	case 1:
	default:
		return "typed"
	}
	marked := ""
	for _, option := range choices {
		address := option.GetValue()
		if address == held[0] {
			return address
		}
		if marked == "" && strings.HasSuffix(address, ":") && strings.HasPrefix(held[0], address) {
			marked = address
		}
	}
	return cmp.Or(marked, "typed")
}

// restOf returns what the held delivery setting current has after the colon of target's kind, which the person completing an address
// of that target starts from, or "" when current holds no single address of that target.
func restOf(target *runnerv1.Target, current string) string {
	held := runner.Split(current)
	if len(held) != 1 {
		return ""
	}
	kind, rest, ok := strings.Cut(held[0], ":")
	if !ok || !strings.EqualFold(kind, target.GetKind()) {
		return ""
	}
	return rest
}

// rest prompts for the address suffix after the target kind prefix.
func (p *picker) rest(target *runnerv1.Target, current string) tea.Cmd {
	rest := restOf(target, current)
	named := plain(target.GetTitle())
	field := cards.Field{ID: "rest", Label: named, Help: strs.Full("Enter " + plain(target.GetRest())), Value: rest, Required: true}
	return p.kit.Ask(p.hub, named, field, "Choose", func(text string) tea.Cmd {
		return p.checked(target.GetKind() + ":" + strings.TrimSpace(text))
	})
}

// typed prompts for a comma-separated list of delivery addresses.
func (p *picker) typed(current string) tea.Cmd {
	field := cards.Field{ID: "addresses", Label: "Addresses", Value: current, Required: true,
		Help: "Comma-separated targets."}
	return p.kit.Ask(p.hub, "Deliver to", field, "Choose", func(text string) tea.Cmd { return p.checked(strings.TrimSpace(text)) })
}

// checked validates address via the server before saving it to the setting.
func (p *picker) checked(address string) tea.Cmd {
	p.hub.Busy("Checking target...")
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
