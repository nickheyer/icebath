package app

import (
	"context"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the services
const ServicesScreen = "services"

// Keymap context of the rows of the services
const servicesContext = "services"

var serviceKeys = []keys.Action{
	{ID: "services.up", Context: servicesContext, Label: "up", Doc: "Bring the service in hand up and keep it up", Default: []string{"u"}},
	{ID: "services.down", Context: servicesContext, Label: "down", Doc: "Take the service in hand down in every icebath of this computer",
		Default: []string{"d"}},
	{ID: "services.once", Context: servicesContext, Label: "once", Doc: "Run the service in hand and do not start it again once it ends",
		Default: []string{"o"}},
	{ID: "services.restart", Context: servicesContext, Label: "restart", Doc: "Stop the service in hand and start it again",
		Default: []string{"r"}},
}

// The screen of the services, which reads the health of the server it talks to beside them
func servicesScreen(service runnerv1connect.RunnerServiceClient, health serverv1connect.ServerServiceClient) tui.Screen {
	return tui.Screen{
		ID:      ServicesScreen,
		Group:   tui.GroupApp,
		Order:   66,
		Title:   "Services",
		Short:   "See whether icebath is well, and bring what it keeps going up, down or back",
		Slash:   []string{"services"},
		Actions: serviceKeys,
		Where:   map[string]string{servicesContext: "the services"},
		Open: func(kit *tui.Kit, _ string) tea.Cmd {
			return (&services{kit: kit, service: service, health: health}).open()
		},
	}
}

// The services of every icebath of this computer and the health of the one the app talks to, read again while they are shown
type services struct {
	kit     *tui.Kit
	service runnerv1connect.RunnerServiceClient
	health  serverv1connect.ServerServiceClient
	hub     *cards.Hub
	list    *cards.List
	// The services and the health as last read
	rows   []*runnerv1.Service
	well   *serverv1.HealthResponse
	loaded bool
	err    error
	// Count of the reads asked and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of the times what was read changed, and the rows of the list as last made from it
	gen      int
	table    table
	watching bool
	reading  bool
}

func (s *services) open() tea.Cmd {
	t := s.kit.Env.Theme
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Services",
		Glyph:   t.Glyphs.Server,
		Key:     ServicesScreen,
		Context: cards.HubContext,
		Shared:  []string{servicesContext},
		Primary: "services.restart",
		Columns: []render.Column{{}, {Max: 24}, {Flex: 1}},
		// The rows are made again once what was read or the look changed, and once a second for how long each has been up
		Rows: func() [][]string {
			return s.table.of(s.gen, s.kit.Env.Theme.ID(), true, func() [][]string {
				rows := make([][]string, len(s.rows))
				for i, row := range s.rows {
					rows[i] = s.cells(row)
				}
				return rows
			})
		},
		Group: func(i int) string {
			if i < 0 || i >= len(s.rows) {
				return ""
			}
			return where(s.rows[i])
		},
		Words: func(i int) string {
			if i < 0 || i >= len(s.rows) {
				return ""
			}
			return s.rows[i].GetName() + " " + s.rows[i].GetAbout()
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return s.detail(s.rows[i])
		},
		Intro: s.intro,
		Banner: func() string {
			if s.err != nil {
				return render.Bad(tui.Reason(s.err), s.kit.Env.Theme)
			}
			return ""
		},
		Empty: func() string {
			if !s.loaded {
				return ""
			}
			return tui.Waiting(s.loaded, s.err, "No service runs in this icebath.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return s.watch() },
		Free:    map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			row := s.rows[i]
			var out []wm.Hint
			if row.GetWanted() {
				out = append(out, wm.Hint{Action: "services.restart", Label: "restart"}, wm.Hint{Action: "services.down", Label: "down"})
			} else {
				out = append(out, wm.Hint{Action: "services.up", Label: "up"})
			}
			if !row.GetOnce() {
				out = append(out, wm.Hint{Action: "services.once", Label: "once"})
			}
			return out
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"services.up":   func(_ *cards.List, i int) tea.Cmd { return s.control(s.rows[i], runner.VerbUp) },
			"services.once": func(_ *cards.List, i int) tea.Cmd { return s.control(s.rows[i], runner.VerbOnce) },
			"services.restart": func(l *cards.List, i int) tea.Cmd {
				row := s.rows[i]
				l.Confirm(cards.Question{Text: "Start " + row.GetTitle() + " again?", Verb: "Restart"}, func() tea.Cmd {
					return s.control(row, runner.VerbRestart)
				})
				return nil
			},
			"services.down": func(l *cards.List, i int) tea.Cmd {
				row := s.rows[i]
				l.Confirm(cards.Question{Text: "Take " + row.GetTitle() + " down in every icebath of this computer?", Verb: "Take down"},
					func() tea.Cmd { return s.control(row, runner.VerbDown) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.hub.Busy("Reading the services...")
				s.reading = true
				return s.load()
			},
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(ServicesScreen, s.list)
	s.hub = hub
	s.hub.Busy("Reading the services...")
	s.reading = true
	return tea.Batch(cmd, s.load(), s.watch())
}

// Heading of the icebath a service runs in
func where(row *runnerv1.Service) string {
	switch {
	case !row.GetElsewhere():
		return "This icebath"
	case row.GetServer():
		return "icebath server, process " + strconv.Itoa(int(row.GetPid()))
	}
	return "A window, process " + strconv.Itoa(int(row.GetPid()))
}

// Lines above the services: whether the icebath the app talks to is well, and what is not
func (s *services) intro() []string {
	t := s.kit.Env.Theme
	switch {
	case s.well == nil:
		return nil
	case s.well.GetWell():
		return []string{render.Good("icebath is well: it serves at "+s.well.GetAddress()+" and every service it wants up is up and ready.", t)}
	case s.well.GetAddress() == "":
		return []string{render.Dim("This icebath is a window that serves no address, so nothing asks whether it is well.", t)}
	}
	lines := []string{render.Bad("icebath is not well.", t)}
	for _, problem := range s.well.GetProblems() {
		lines = append(lines, render.Warm(problem.GetTitle()+": "+problem.GetWhy(), t))
	}
	return lines
}

// Cells of a row: what the service is, its name, and how it stands
func (s *services) cells(row *runnerv1.Service) []string {
	t := s.kit.Env.Theme
	said := strs.Capital(row.GetSaid())
	state := render.Good(said, t)
	switch {
	case row.GetGone() != "" || row.GetLate() || row.GetFailing() >= 3:
		state = render.Bad(said, t)
	case !row.GetWanted():
		state = render.Dim(said, t)
	case row.GetUnwell() != "":
		state = render.Warm(said, t)
	}
	return []string{row.GetTitle(), render.Dim(row.GetName(), t), state}
}

// Lines under the list about a service
func (s *services) detail(row *runnerv1.Service) []string {
	t := s.kit.Env.Theme
	lines := []string{render.Dim(strs.Full(row.GetAbout()), t)}
	if why := row.GetUnwell(); why != "" {
		lines = append(lines, render.Warm(why, t))
	}
	if row.GetHeld() {
		lines = append(lines, render.Dim("A person took it down, and every icebath of this computer keeps it down until it is brought up.", t))
	}
	if last := row.GetLast(); last != nil {
		ended := "Its last run ended " + render.Relative(last.GetAt().AsTime()) + " after " + strs.Rounded(last.GetRan().AsDuration()) +
			": " + last.GetCause()
		if last.GetKind() == runner.EndStopped {
			lines = append(lines, render.Dim(ended, t))
		} else {
			lines = append(lines, render.Warm(ended, t))
		}
	}
	var facts []string
	if row.GetStarts() > 0 {
		facts = append(facts, "Started "+strs.Count(int(row.GetStarts()), "time"))
	}
	if row.GetDeaths() > 0 {
		facts = append(facts, strs.Agreeing(int(row.GetDeaths()), "run", "died", "died"))
	}
	if next := row.GetNext(); next != nil {
		facts = append(facts, "Starts again "+render.Relative(next.AsTime()))
	}
	if limit := row.GetLimit(); limit != nil {
		facts = append(facts, "Takes up to "+strs.Span(limit.AsDuration())+" to stop")
	}
	if len(facts) > 0 {
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
	}
	if len(row.GetProfiles()) > 0 {
		lines = append(lines, render.Dim("Works for "+strs.And(row.GetProfiles())+".", t))
	}
	return lines
}

// Reads the services and the health again. A read that answers after one asked later is dropped, and one that answers what the list
// holds changes nothing
func (s *services) load() tea.Cmd {
	s.asked++
	at := s.asked
	rows, well := s.rows, s.well
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		listed, err := s.service.Services(s.kit.Env.Ctx, &runnerv1.ServicesRequest{})
		var health *serverv1.HealthResponse
		if err == nil {
			// Health that could not be read leaves the line above the list as it was
			health, _ = s.health.Health(s.kit.Env.Ctx, &serverv1.HealthRequest{})
		}
		same := err == nil && proto.Equal(&runnerv1.ServicesResponse{Services: rows}, listed) &&
			(health == nil || well != nil && proto.Equal(health, well))
		return func() tea.Cmd {
			if at <= s.heard {
				return nil
			}
			s.heard = at
			var note tea.Cmd
			if s.reading {
				s.reading = false
				s.hub.Quiet()
				if err != nil && len(s.rows) > 0 {
					note = s.hub.Fail(tui.Reason(err))
				}
			}
			changed := err != nil || s.err != nil || !same || !s.loaded
			s.loaded, s.err = true, err
			if err == nil && changed {
				s.rows = listed.GetServices()
				if health != nil {
					s.well = health
				}
				s.gen++
			}
			if changed {
				s.list.Refresh()
			}
			return note
		}
	})
}

// Reads the services again every little while, while the list is in view
func (s *services) watch() tea.Cmd {
	if s.watching {
		return nil
	}
	s.watching = true
	return s.tick()
}

func (s *services) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !s.hub.Shown():
				s.watching = false
				return nil
			case s.hub.Waiting():
				return s.tick()
			}
			return tea.Batch(s.load(), s.tick())
		}
	})
}

// Asks the service the verb in the icebath it runs in, then reads the services again
func (s *services) control(row *runnerv1.Service, verb string) tea.Cmd {
	s.hub.Busy(strs.Capital(verb) + " " + row.GetTitle() + "...")
	pid := int32(0)
	if row.GetElsewhere() {
		pid = row.GetPid()
	}
	return tui.Call(s.hub, func() (*runnerv1.ControlResponse, error) {
		ctx, cancel := context.WithTimeout(s.kit.Env.Ctx, time.Minute)
		defer cancel()
		return s.service.Control(ctx, &runnerv1.ControlRequest{Name: row.GetName(), Verb: verb, Pid: pid})
	}, func(done *runnerv1.ControlResponse) tea.Cmd {
		return tea.Batch(s.hub.Done(done.GetDone()), s.load())
	})
}
