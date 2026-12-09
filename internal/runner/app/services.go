package app

import (
	"context"
	"strconv"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// ServicesScreen identifies the Services screen
const ServicesScreen = "services"

// servicesContext is the keymap context for the service rows
const servicesContext = "services"

var serviceKeys = []keys.Action{
	{ID: "services.up", Context: servicesContext, Label: "up", Doc: "Start the selected service and keep it running", Default: []string{"u"}},
	{ID: "services.down", Context: servicesContext, Label: "down", Doc: "Stop the selected service across this computer",
		Default: []string{"d"}},
	{ID: "services.once", Context: servicesContext, Label: "once", Doc: "Run the selected service once",
		Default: []string{"o"}},
	{ID: "services.restart", Context: servicesContext, Label: "restart", Doc: "Restart the selected service",
		Default: []string{"r"}},
}

// servicesScreen returns the Services screen, which lists the services beside the connected server health
func servicesScreen(service runnerv1connect.RunnerServiceClient, health serverv1connect.ServerServiceClient) tui.Screen {
	return tui.Screen{
		ID:      ServicesScreen,
		Group:   tui.GroupApp,
		Order:   66,
		Title:   "Services",
		Short:   "Check health and manage background services",
		Slash:   []string{"services"},
		Actions: serviceKeys,
		Where:   map[string]string{servicesContext: "the services"},
		Open: func(kit *tui.Kit, _ string) tea.Cmd {
			return (&services{kit: kit, service: service, health: health}).open()
		},
	}
}

// services is the list of services in every icebath on this computer, with the connected server health, read again while the list is on
// screen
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
	// gen counts the changes in the read data, and table keeps the list rows from the last build
	gen      int
	table    table
	watching bool
	// reading is the number of the busy note that shows while the user waits for a read, and zero while no one waits
	reading int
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
		Columns: []render.Column{{}, {}, {Flex: 1}},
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
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return serviceFacts(s.rows[i])
		},
		// Whether icebath is well sits in the frame's trailer, so no row moves when the health is read
		Status: s.status,
		Empty: func() string {
			if !s.loaded {
				return ""
			}
			return tui.Waiting(s.loaded, s.err, "No services yet.")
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
				l.Confirm(cards.Question{Text: "Start " + plain(row.GetTitle()) + " again?", Verb: "Restart"}, func() tea.Cmd {
					return s.control(row, runner.VerbRestart)
				})
				return nil
			},
			"services.down": func(l *cards.List, i int) tea.Cmd {
				row := s.rows[i]
				l.Confirm(cards.Question{Text: "Stop " + plain(row.GetTitle()) + " in every icebath on this computer?", Verb: "Stop"},
					func() tea.Cmd { return s.control(row, runner.VerbDown) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.reading = s.hub.Busy("Reading the services...")
				return s.load()
			},
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(ServicesScreen, s.list)
	s.hub = hub
	s.reading = s.hub.Busy("Reading the services...")
	return tea.Batch(cmd, s.load(), s.watch())
}

// where returns the group heading for the icebath that runs a service: This icebath, another icebath server with its process ID, or a
// window with its process ID
func where(row *runnerv1.Service) string {
	switch {
	case !row.GetElsewhere():
		return "This icebath"
	case row.GetServer():
		return "icebath server, process " + strconv.Itoa(int(row.GetPid()))
	}
	return "A window, process " + strconv.Itoa(int(row.GetPid()))
}

// status returns the frame's trailer: whether the icebath the app talks to is well, and where it serves.
func (s *services) status() string {
	switch {
	case s.well == nil:
		return ""
	case s.well.GetWell():
		return "Well, serving at " + plain(s.well.GetAddress())
	case s.well.GetAddress() == "":
		return "No health checks"
	}
	return "Not well"
}

// cells returns the row cells for a service: its title, its name, and its state, colored by health
func (s *services) cells(row *runnerv1.Service) []string {
	t := s.kit.Env.Theme
	said := strs.Capital(plain(row.GetSaid()))
	state := render.Good(said, t)
	switch {
	case row.GetGone() != "" || row.GetLate() || row.GetFailing() >= 3:
		state = render.Bad(said, t)
	case !row.GetWanted():
		state = render.Dim(said, t)
	case row.GetUnwell() != "":
		state = render.Warm(said, t)
	}
	return []string{plain(row.GetTitle()), render.Dim(plain(row.GetName()), t), state}
}

// detail returns the lines under the list about a service: what it does, why it is unwell and how its last run ended, each made safe to
// draw, since a run's failure names its cause
func (s *services) detail(row *runnerv1.Service) []string {
	t := s.kit.Env.Theme
	lines := []string{render.Dim(strs.Full(plain(row.GetAbout())), t)}
	if why := plain(row.GetUnwell()); why != "" {
		lines = append(lines, render.Warm(why, t))
	}
	if row.GetHeld() {
		lines = append(lines, render.Dim("A user stopped it, and it stays down in every icebath on this computer until it is brought up.", t))
	}
	if last := row.GetLast(); last != nil {
		ended := "Its last run ended " + strs.Relative(last.GetAt().AsTime()) + " after " + strs.Rounded(last.GetRan().AsDuration()) +
			": " + plain(last.GetCause())
		if last.GetKind() == runner.EndStopped {
			lines = append(lines, render.Dim(ended, t))
		} else {
			lines = append(lines, render.Warm(ended, t))
		}
	}
	return lines
}

// serviceFacts returns a service's labeled values: its start and death counts, its next start, its stop time limit and its profiles.
func serviceFacts(row *runnerv1.Service) []render.Fact {
	starts, deaths, next, limit := "", "", "", ""
	if n := row.GetStarts(); n > 0 {
		starts = strs.Number(float64(n))
	}
	if n := row.GetDeaths(); n > 0 {
		deaths = strs.Number(float64(n))
	}
	if at := row.GetNext(); at != nil {
		next = strs.Relative(at.AsTime())
	}
	if d := row.GetLimit(); d != nil {
		limit = strs.Span(d.AsDuration())
	}
	profiles := make([]string, len(row.GetProfiles()))
	for i, name := range row.GetProfiles() {
		profiles[i] = plain(name)
	}
	return []render.Fact{{Label: "Starts", Value: starts}, {Label: "Runs that died", Value: deaths}, {Label: "Starts again", Value: next},
		{Label: "Stop time limit", Value: limit}, {Label: "Profiles", Value: strs.And(profiles)}}
}

// load reads the services and the health again. The page drops a read that answers after a later read, and a read that returns the listed
// services and health changes nothing
func (s *services) load() tea.Cmd {
	s.asked++
	at := s.asked
	rows, well := s.rows, s.well
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		listed, err := s.service.Services(s.kit.Env.Ctx, &runnerv1.ServicesRequest{})
		var health *serverv1.HealthResponse
		if err == nil {
			// When the health cannot be read, the status line keeps the earlier health
			health, _ = s.health.Health(s.kit.Env.Ctx, &serverv1.HealthRequest{})
		}
		same := err == nil && proto.Equal(&runnerv1.ServicesResponse{Services: rows}, listed) &&
			(health == nil || well != nil && proto.Equal(health, well))
		return func() tea.Cmd {
			if at <= s.heard {
				return nil
			}
			s.heard = at
			// A failed read raises a toast when the failure is new or the user waits on the read
			var note tea.Cmd
			if err != nil && (s.reading != 0 || s.err == nil || lang.Reason(err) != lang.Reason(s.err)) {
				note = s.hub.Fail(lang.Reason(err))
			}
			s.hub.Over(s.reading)
			s.reading = 0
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

// watch reads the services again every few seconds while the list is on screen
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

// control sends the verb to the service in the icebath that runs it, then reads the services again
func (s *services) control(row *runnerv1.Service, verb string) tea.Cmd {
	s.hub.Busy(strs.Capital(verb) + " " + plain(row.GetTitle()) + "...")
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
