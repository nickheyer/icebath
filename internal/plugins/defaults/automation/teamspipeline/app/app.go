package app

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	teamspipelinev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the summaries of Teams meetings
const Screen = "teams-pipeline"

const pageContext = "teams-pipeline"

// How often the page reads how the meetings stand while it is shown
const refresh = 5 * time.Second

// Meetings the page lists
const shownJobs = 12

var pageKeys = []keys.Action{
	{ID: "teams.switch", Context: pageContext, Label: "on or off", Doc: "Turn the summaries of Teams meetings on or off", Default: []string{"o"}},
	{ID: "teams.maintain", Context: pageContext, Label: "renew", Doc: "Renew the subscriptions now", Default: []string{"m"}},
	{ID: "teams.retry", Context: pageContext, Label: "try again", Doc: "Try the newest failed meeting again", Default: []string{"r"}},
	{ID: "teams.summary", Context: pageContext, Label: "summary", Doc: "Read the newest summary", Default: []string{"v"}},
	{ID: "teams.settings", Context: pageContext, Label: "settings", Doc: "Open the settings of Teams meetings", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := teamspipelinev1connect.NewTeamsPipelineServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   75,
		Title:   "Teams meetings",
		Short:   "Summaries of your Microsoft Teams meetings",
		Slash:   []string{"teams-pipeline"},
		Usage:   "[@profile] [status|jobs|job <id>|run <id>|ask <meeting>|subscriptions|maintain|on|off ...]",
		Actions: pageKeys,
		Where:   map[string]string{pageContext: "Teams meetings"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// The page of one profile's meetings, read again while it is shown
type page struct {
	kit      *tui.Kit
	service  teamspipelinev1connect.TeamsPipelineServiceClient
	profile  string
	hub      *cards.Hub
	card     *cards.Page
	standing *teamspipelinev1.Standing
	jobs     []*teamspipelinev1.Job
	err      error
	loaded   bool
	asked    time.Time
	watching bool
}

func (p *page) open(words string) tea.Cmd {
	p.asked = time.Now()
	p.card = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Teams meetings",
		Key:     Screen,
		Lines:   p.view,
		Context: pageContext,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"teams.switch":   p.toggle,
			"teams.maintain": func(*cards.Page) tea.Cmd { return p.maintain() },
			"teams.retry":    func(*cards.Page) tea.Cmd { return p.retry() },
			"teams.summary":  func(*cards.Page) tea.Cmd { return p.summary() },
			"teams.settings": func(*cards.Page) tea.Cmd { return p.settings() },
		},
		Hints: func(*cards.Page) []wm.Hint {
			turn := "turn on"
			if p.standing.GetEnabled() {
				turn = "turn off"
			}
			return []wm.Hint{{Action: "teams.switch", Label: turn}, {Action: "teams.maintain", Label: "renew"},
				{Action: "teams.retry", Label: "try again"}, {Action: "teams.summary", Label: "summary"}, {Action: "teams.settings", Label: "settings"}}
		},
		Frame: func() (int, bool) {
			if p.loaded {
				return -1, false
			}
			return cards.SpinFrame(p.asked), true
		},
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	cmds := []tea.Cmd{cmd, p.load(), p.watch()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// Time of a stamp, zero for none
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// Lines of the page: whether summaries are made and through whose app, where Microsoft posts, the subscriptions, the meetings and what
// keeps it from working
func (p *page) view(w int) []string {
	t := p.kit.Env.Theme
	width := max(w, 1)
	wrap := func(text string) []string { return strings.Split(render.Wrap(text, width), "\n") }
	switch {
	case !p.loaded:
		return []string{cards.Spinning("Reading how the meetings stand...", p.asked, t)}
	case p.err != nil && p.standing == nil:
		return wrap(render.Bad("How the meetings stand could not be read. "+tui.Reason(p.err), t))
	}
	s := p.standing
	var lines []string
	switch {
	case s.GetEnabled() && len(s.GetProblems()) > 0:
		lines = append(lines, render.Bad(t.Glyphs.Fail+" On, and something keeps it from working", t))
	case s.GetEnabled():
		lines = append(lines, render.Good(t.Glyphs.Live+" On, through the app of "+s.GetFrom(), t))
	default:
		// With no place named, a summary is told as a notice of the profile's windows
		goes := "a notice"
		if deliver := strings.TrimSpace(s.GetDeliver()); deliver != "" {
			goes = deliver
		}
		lines = append(lines, render.Dim(t.Glyphs.Hollow+" Off", t))
		lines = append(lines, wrap(render.Dim("Once it is on, the transcript of each Teams meeting Microsoft tells of leaves Microsoft for the "+
			"helper model of meeting summaries, and the summary goes to "+goes+" and to any other place the settings name.", t))...)
	}
	lines = append(lines, "")
	facts := [][2]string{{"App", s.GetClient()}, {"Organisation", s.GetTenant()}, {"Posts to", s.GetNotify()},
		{"Told of", strings.Join(s.GetResources(), ", ")}, {"Summary goes to", s.GetDeliver()}}
	for _, fact := range facts {
		if fact[1] != "" {
			lines = append(lines, wrap(render.Dim(fact[0]+": ", t)+fact[1])...)
		}
	}
	if subs := s.GetSubscriptions(); len(subs) > 0 {
		lines = append(lines, "", render.Dim("Subscriptions", t))
		for _, sub := range subs {
			lines = append(lines, wrap(sub.GetId()+"  "+sub.GetResource()+"  "+strings.ReplaceAll(sub.GetStatus(), "_", " ")+", ends "+
				render.Relative(timeOf(sub.GetExpires())))...)
		}
	}
	if len(p.jobs) > 0 {
		lines = append(lines, "", render.Dim("Meetings", t))
		for _, job := range p.jobs {
			line := timeOf(job.GetUpdated()).Local().Format("01-02 15:04") + "  " + strings.ReplaceAll(job.GetStatus(), "_", " ") + "  " +
				job.GetTitle()
			switch job.GetStatus() {
			case "failed":
				lines = append(lines, wrap(render.Bad(line, t))...)
			case "retry_scheduled":
				lines = append(lines, wrap(render.Warm(line+", tries "+strconv.Itoa(int(job.GetTries())), t))...)
			default:
				lines = append(lines, wrap(line)...)
			}
		}
	}
	for _, problem := range s.GetProblems() {
		lines = append(lines, wrap(render.Bad(problem, t))...)
	}
	for _, warning := range s.GetWarnings() {
		lines = append(lines, wrap(render.Warm(warning, t))...)
	}
	return lines
}

// Reads how the meetings stand
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &teamspipelinev1.ProfileRequest{Profile: p.profile})
		var jobs []*teamspipelinev1.Job
		if err == nil {
			if listed, err := p.service.Jobs(p.kit.Env.Ctx, &teamspipelinev1.JobsRequest{Profile: p.profile, Limit: shownJobs}); err == nil {
				jobs = listed.GetJobs()
			}
		}
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			if err == nil {
				p.standing, p.jobs = got.GetStanding(), jobs
			}
			return nil
		}
	})
}

// Reads how the meetings stand every little while, while the page is in view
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
			return tea.Batch(p.load(), p.tick())
		}
	})
}

// A page of lines, each wrapped to the width
func (p *page) text(title string, lines []string) *cards.Page {
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: Screen + ":said", Lines: func(w int) []string {
		var out []string
		for _, line := range lines {
			out = append(out, strings.Split(render.Wrap(line, max(w, 8)), "\n")...)
		}
		return out
	}})
}

// Runs words typed after /teams-pipeline on the screen: a short answer along the bottom, a longer one on a page of its own
func (p *page) command(words string) tea.Cmd {
	return tui.Call(p.hub, func() (*teamspipelinev1.SaidResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &teamspipelinev1.CommandRequest{Profile: p.profile, Line: words})
	}, func(response *teamspipelinev1.SaidResponse) tea.Cmd {
		said := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		return tea.Batch(p.hub.Push(p.text("/teams-pipeline "+words, strings.Split(said, "\n"))), p.load())
	})
}

// Turns the summaries on or off, asking first: turning them on says what leaves Microsoft and for where
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetEnabled()
	question := cards.Question{Text: "Stop summarizing Teams meetings?", Verb: "Turn off"}
	if on {
		question = cards.Question{Text: "Send the transcript of each Teams meeting Microsoft tells of to the helper model of meeting summaries, " +
			"and its summary to the places of the settings?", Verb: "Turn on"}
	}
	card.Confirm(question, func() tea.Cmd {
		p.hub.Busy("Changing it...")
		return tui.Call(p.hub, func() (*teamspipelinev1.StatusResponse, error) {
			return p.service.Switch(p.kit.Env.Ctx, &teamspipelinev1.SwitchRequest{Profile: p.profile, On: on})
		}, func(changed *teamspipelinev1.StatusResponse) tea.Cmd {
			p.standing = changed.GetStanding()
			return p.hub.Done(changed.GetSaid())
		})
	})
	return nil
}

// Renews the subscriptions that end soon and makes those missing
func (p *page) maintain() tea.Cmd {
	p.hub.Busy("Looking after the subscriptions...")
	return tui.Call(p.hub, func() (*teamspipelinev1.SaidResponse, error) {
		return p.service.Maintain(p.kit.Env.Ctx, &teamspipelinev1.ProfileRequest{Profile: p.profile})
	}, func(said *teamspipelinev1.SaidResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(said.GetSaid()), p.load())
	})
}

// Tries the newest failed or waiting meeting again now
func (p *page) retry() tea.Cmd {
	for _, job := range p.jobs {
		if job.GetStatus() != "failed" && job.GetStatus() != "retry_scheduled" {
			continue
		}
		p.hub.Busy("Trying " + job.GetTitle() + " again...")
		return tui.Call(p.hub, func() (*teamspipelinev1.JobResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &teamspipelinev1.JobRequest{Profile: p.profile, Id: job.GetId()})
		}, func(ran *teamspipelinev1.JobResponse) tea.Cmd {
			if ran.GetJob().GetStatus() != "completed" {
				return tea.Batch(p.hub.Fail(ran.GetSaid()), p.load())
			}
			return tea.Batch(p.hub.Done(ran.GetSaid()), p.load())
		})
	}
	return p.hub.Fail("No meeting failed or waits to be tried again.")
}

// Shows the newest summary
func (p *page) summary() tea.Cmd {
	for _, job := range p.jobs {
		if job.GetStatus() != "completed" {
			continue
		}
		return tui.Call(p.hub, func() (*teamspipelinev1.JobResponse, error) {
			return p.service.Job(p.kit.Env.Ctx, &teamspipelinev1.JobRequest{Profile: p.profile, Id: job.GetId()})
		}, func(read *teamspipelinev1.JobResponse) tea.Cmd {
			lines := strings.Split(read.GetJob().GetSummary(), "\n")
			for _, place := range read.GetJob().GetDelivered() {
				lines = append(lines, "To "+place)
			}
			return p.hub.Push(p.text(read.GetJob().GetTitle(), lines))
		})
	}
	return p.hub.Fail("No meeting was summarized yet.")
}

// Opens the settings of the meetings for the profile of the page
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, pipelineconfig.Key)))
}
