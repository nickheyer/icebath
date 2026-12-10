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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for Teams meeting summaries.
const Screen = "teams-pipeline"

const pageContext = "teams-pipeline"

// refresh is the polling interval while the Teams meetings screen is open.
const refresh = 5 * time.Second

var pageKeys = []keys.Action{
	{ID: "teams.switch", Context: pageContext, Label: "toggle", Doc: "Enable or disable Teams meeting summaries", Default: []string{"o"}},
	{ID: "teams.maintain", Context: pageContext, Label: "renew", Doc: "Renew subscriptions now", Default: []string{"m"}},
	{ID: "teams.retry", Context: pageContext, Label: "retry", Doc: "Retry the latest failed meeting", Default: []string{"r"}},
	{ID: "teams.summary", Context: pageContext, Label: "summary", Doc: "View the latest summary", Default: []string{"v"}},
	{ID: "teams.settings", Context: pageContext, Label: "settings", Doc: "Open Teams meetings settings", Default: []string{"s"}},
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

// page manages the Teams meetings UI for a single profile.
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
	watching bool
}

func (p *page) open(words string) tea.Cmd {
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
			turn := "enable"
			if p.standing.GetEnabled() {
				turn = "disable"
			}
			return []wm.Hint{{Action: "teams.switch", Label: turn}, {Action: "teams.maintain", Label: "renew"},
				{Action: "teams.retry", Label: "retry"}, {Action: "teams.summary", Label: "summary"}, {Action: "teams.settings", Label: "settings"}}
		},
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	p.hub.Busy("Loading meeting status...")
	cmds := []tea.Cmd{cmd, p.load(), p.watch()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// timeOf returns the timestamp as a time.Time, or the zero time if at is nil.
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// drawable sanitizes text from Microsoft Teams or the pipeline service for safe terminal display while preserving line breaks.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain collapses drawable text onto a single line.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// view renders the Teams meetings status, configuration summary, subscriptions, and meeting jobs.
func (p *page) view(w int) []string {
	t := p.kit.Env.Theme
	switch {
	case !p.loaded:
		return nil
	case p.standing == nil:
		return []string{render.Dim(tui.Waiting(p.loaded, p.err, ""), t)}
	}
	s := p.standing
	var lines []string
	switch {
	case s.GetEnabled() && len(s.GetProblems()) > 0:
		lines = append(lines, render.Bad(t.Glyphs.Fail+" Enabled, with errors", t))
	case s.GetEnabled():
		lines = append(lines, render.Good(t.Glyphs.Live+" Enabled (via "+plain(s.GetFrom())+" app)", t))
	default:
		lines = append(lines, render.Dim(t.Glyphs.Hollow+" Disabled", t))
	}
	settings := render.Facts([]render.Fact{{Label: "App", Value: plain(s.GetClient())}, {Label: "Organisation", Value: plain(s.GetTenant())},
		{Label: "Posts to", Value: plain(s.GetNotify())}, {Label: "Resources", Value: plain(strings.Join(s.GetResources(), ", "))},
		{Label: "Summary destination", Value: plain(s.GetDeliver())}}, w, t)
	var subs [][]string
	for _, sub := range s.GetSubscriptions() {
		subs = append(subs, []string{plain(sub.GetId()), plain(sub.GetResource()), strings.ReplaceAll(plain(sub.GetStatus()), "_", " "),
			render.Dim("Expires "+strs.Relative(timeOf(sub.GetExpires())), t)})
	}
	var meetings [][]string
	for _, job := range p.jobs {
		status := strings.ReplaceAll(plain(job.GetStatus()), "_", " ")
		switch job.GetStatus() {
		case "failed":
			status = render.Bad(status, t)
		case "retry_scheduled":
			status = render.Warm(status+", "+strconv.Itoa(int(job.GetTries()))+" tries", t)
		}
		meetings = append(meetings, []string{render.Dim(timeOf(job.GetUpdated()).Local().Format("01-02 15:04"), t), status, plain(job.GetTitle())})
	}
	table := func(rows [][]string, cols ...render.Column) []string {
		if len(rows) == 0 {
			return nil
		}
		return strings.Split(render.Table(cols, rows, w, t), "\n")
	}
	var trouble []string
	for _, problem := range s.GetProblems() {
		trouble = append(trouble, render.Bad(drawable(problem), t))
	}
	for _, warning := range s.GetWarnings() {
		trouble = append(trouble, render.Warm(drawable(warning), t))
	}
	return render.Blocks(lines, settings,
		render.Section("Subscriptions", table(subs, render.Column{}, render.Column{Flex: 1}, render.Column{}, render.Column{}), t),
		render.Section("Meetings", table(meetings, render.Column{}, render.Column{}, render.Column{Flex: 1}), t), trouble)
}

// load fetches current standing and meeting jobs, surfacing a toast only on the first error after a success.
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &teamspipelinev1.ProfileRequest{Profile: p.profile})
		var jobs []*teamspipelinev1.Job
		if err == nil {
			if listed, err := p.service.Jobs(p.kit.Env.Ctx, &teamspipelinev1.JobsRequest{Profile: p.profile}); err == nil {
				jobs = listed.GetJobs()
			}
		}
		return func() tea.Cmd {
			if !p.loaded {
				p.hub.Quiet()
			}
			notifyErr := err != nil && p.err == nil
			p.loaded, p.err = true, err
			if err == nil {
				p.standing, p.jobs = got.GetStanding(), jobs
			}
			if notifyErr {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// watch starts periodic background refreshes while the screen is visible.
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

// text builds a scrollable text page from lines, sanitizing both the title and line content.
func (p *page) text(title string, lines []string) *cards.Page {
	var shown []string
	for _, line := range lines {
		shown = append(shown, strings.Split(drawable(line), "\n")...)
	}
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: plain(title), Key: Screen + ":said", Lines: func(int) []string { return shown }})
}

// command executes a /teams-pipeline subcommand, showing single-line output in the status bar and multi-line output on a new page.
func (p *page) command(words string) tea.Cmd {
	return tui.Call(p.hub, func() (*teamspipelinev1.SaidResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &teamspipelinev1.CommandRequest{Profile: p.profile, Line: words})
	}, func(response *teamspipelinev1.SaidResponse) tea.Cmd {
		output := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(output, "\n") {
			return tea.Batch(p.hub.Done(output), p.load())
		}
		return tea.Batch(p.hub.Push(p.text("/teams-pipeline "+words, strings.Split(output, "\n"))), p.load())
	})
}

// toggle prompts for confirmation before enabling or disabling Teams meeting summaries.
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetEnabled()
	question := cards.Question{Text: "Stop summarizing Teams meetings?", Verb: "Disable"}
	if on {
		question = cards.Question{Text: "Send each subscribed Teams meeting's transcript to the meeting summaries helper model, " +
			"and its summary to the configured destinations?", Verb: "Enable"}
	}
	card.Confirm(question, func() tea.Cmd {
		p.hub.Busy("Updating...")
		return tui.Call(p.hub, func() (*teamspipelinev1.StatusResponse, error) {
			return p.service.Switch(p.kit.Env.Ctx, &teamspipelinev1.SwitchRequest{Profile: p.profile, On: on})
		}, func(changed *teamspipelinev1.StatusResponse) tea.Cmd {
			p.standing = changed.GetStanding()
			return p.hub.Done(changed.GetSaid())
		})
	})
	return nil
}

// maintain renews expiring subscriptions and creates any missing ones.
func (p *page) maintain() tea.Cmd {
	p.hub.Busy("Updating subscriptions...")
	return tui.Call(p.hub, func() (*teamspipelinev1.SaidResponse, error) {
		return p.service.Maintain(p.kit.Env.Ctx, &teamspipelinev1.ProfileRequest{Profile: p.profile})
	}, func(said *teamspipelinev1.SaidResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(said.GetSaid()), p.load())
	})
}

// retry reruns the latest failed or retry-scheduled meeting job.
func (p *page) retry() tea.Cmd {
	for _, job := range p.jobs {
		if job.GetStatus() != "failed" && job.GetStatus() != "retry_scheduled" {
			continue
		}
		p.hub.Busy("Retrying " + plain(job.GetTitle()) + "...")
		return tui.Call(p.hub, func() (*teamspipelinev1.JobResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &teamspipelinev1.JobRequest{Profile: p.profile, Id: job.GetId()})
		}, func(ran *teamspipelinev1.JobResponse) tea.Cmd {
			if ran.GetJob().GetStatus() != "completed" {
				return tea.Batch(p.hub.Fail(ran.GetSaid()), p.load())
			}
			return tea.Batch(p.hub.Done(ran.GetSaid()), p.load())
		})
	}
	return p.hub.Fail("No failed meetings or pending retries.")
}

// summary opens a page showing the latest completed meeting summary.
func (p *page) summary() tea.Cmd {
	for _, job := range p.jobs {
		if job.GetStatus() != "completed" {
			continue
		}
		return tui.Call(p.hub, func() (*teamspipelinev1.JobResponse, error) {
			return p.service.Job(p.kit.Env.Ctx, &teamspipelinev1.JobRequest{Profile: p.profile, Id: job.GetId()})
		}, func(read *teamspipelinev1.JobResponse) tea.Cmd {
			return p.hub.Push(p.text(read.GetJob().GetTitle(), summaryLines(read.GetJob())))
		})
	}
	return p.hub.Fail("No meeting summaries yet.")
}

// summaryLines returns a meeting summary split into lines, followed by delivery destinations.
func summaryLines(job *teamspipelinev1.Job) []string {
	lines := strings.Split(job.GetSummary(), "\n")
	for _, place := range job.GetDelivered() {
		lines = append(lines, "To "+plain(place))
	}
	return lines
}

// settings navigates to the Teams meetings configuration section for this profile.
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, pipelineconfig.Key)))
}
