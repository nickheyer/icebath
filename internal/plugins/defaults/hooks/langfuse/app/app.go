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
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	langfusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the traces sent to Langfuse
const Screen = "langfuse"

const pageContext = "langfuse"

// How often the page reads how the traces stand while it is shown
const refresh = 3 * time.Second

var pageKeys = []keys.Action{
	{ID: "langfuse.switch", Context: pageContext, Label: "on or off", Doc: "Turn sending the traces to Langfuse on or off", Default: []string{"o"}},
	{ID: "langfuse.test", Context: pageContext, Label: "test", Doc: "Send a test trace to Langfuse", Default: []string{"t"}},
	{ID: "langfuse.flush", Context: pageContext, Label: "send now", Doc: "Send the traces that wait now", Default: []string{"f"}},
	{ID: "langfuse.settings", Context: pageContext, Label: "settings", Doc: "Open the settings of Langfuse", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := langfusev1connect.NewLangfuseServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupMore,
		Order:   70,
		Title:   "Langfuse",
		Short:   "Where the traces of your sessions go in Langfuse",
		Slash:   []string{"langfuse"},
		Usage:   "[@profile]",
		Actions: pageKeys,
		Where:   map[string]string{pageContext: "Langfuse"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open()
		},
	}}
}

// The page of one profile's traces, read again while it is shown
type page struct {
	kit     *tui.Kit
	service langfusev1connect.LangfuseServiceClient
	// Profile the page was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	card    *cards.Page
	// How the traces stood as last read, why they could not be read, and when the first read was asked
	standing *langfusev1.Standing
	err      error
	loaded   bool
	asked    time.Time
	// What the last test or send said, and whether it went
	said     string
	saidWell bool
	watching bool
}

func (p *page) open() tea.Cmd {
	p.asked = time.Now()
	p.card = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Langfuse",
		Key:     Screen,
		Lines:   p.lines,
		Context: pageContext,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"langfuse.switch":   p.toggle,
			"langfuse.test":     p.test,
			"langfuse.flush":    p.flush,
			"langfuse.settings": func(*cards.Page) tea.Cmd { return p.settings() },
		},
		Hints: func(*cards.Page) []wm.Hint {
			turn := "turn on"
			if p.standing.GetEnabled() {
				turn = "turn off"
			}
			return []wm.Hint{{Action: "langfuse.switch", Label: turn}, {Action: "langfuse.test", Label: "test"},
				{Action: "langfuse.flush", Label: "send now"}, {Action: "langfuse.settings", Label: "settings"}}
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
	return tea.Batch(cmd, p.load(), p.watch())
}

// Time of a stamp, zero for none
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// Yes or no
func yes(on bool) string {
	if on {
		return "Yes"
	}
	return "No"
}

// Lines of the page at the width given: how sending stands, what leaves and to where, what is set, how sending went, and what the last
// test or send said
func (p *page) lines(w int) []string {
	t := p.kit.Env.Theme
	width := max(w, 1)
	wrap := func(text string) []string { return strings.Split(render.Wrap(text, width), "\n") }
	switch {
	case !p.loaded:
		return []string{cards.Spinning("Reading how the traces stand...", p.asked, t)}
	case p.err != nil && p.standing == nil:
		return wrap(render.Bad("How the traces stand could not be read. "+tui.Reason(p.err), t))
	}
	s := p.standing
	var lines []string
	switch {
	case s.GetOn() && s.GetKeysRefused():
		lines = append(lines, render.Bad(t.Glyphs.Fail+" On, and Langfuse refused the keys", t))
	case s.GetOn() && s.GetFailure() != "":
		lines = append(lines, render.Warm(t.Glyphs.Warn+" On, and sending fails", t))
	case s.GetOn():
		lines = append(lines, render.Good(t.Glyphs.Live+" On, sending to "+s.GetAddress(), t))
	case s.GetEnabled():
		lines = append(lines, render.Warm(t.Glyphs.Warn+" On, and nothing is sent", t))
	default:
		lines = append(lines, render.Dim(t.Glyphs.Hollow+" Off", t))
	}
	if !s.GetOn() && s.GetOff() != "" {
		lines = append(lines, wrap(render.Dim(s.GetOff(), t))...)
	}
	lines = append(lines, "")
	if s.GetEnabled() {
		lines = append(lines, wrap(s.GetLeaves())...)
	} else {
		lines = append(lines, wrap("Once it is on, the prompts, replies, tool calls and their results of the sessions of this profile leave this "+
			"computer for "+s.GetAddress()+", carrying "+s.GetCarried()+".")...)
	}
	lines = append(lines, "")
	// A secret kept shows dots, as every secret does
	secret := ""
	if s.GetSecretKeySet() {
		secret = "••••••••"
	}
	share := strconv.FormatFloat(s.GetSampleRate()*100, 'f', -1, 64) + "%"
	facts := [][2]string{{"Address", s.GetAddress()}, {"Public key", strings.TrimSpace(s.GetPublicKey())}, {"Secret key", secret},
		{"Content", strs.Full(s.GetCarried())}, {"Share traced", share}, {"Sender named", yes(s.GetEndUser())}, {"Images", yes(s.GetMedia())}}
	if s.GetEnvironment() != "" {
		facts = append(facts, [2]string{"Environment", s.GetEnvironment()})
	}
	if s.GetRelease() != "" {
		facts = append(facts, [2]string{"Release", s.GetRelease()})
	}
	for _, fact := range facts {
		lines = append(lines, wrap(render.Dim(fact[0]+": ", t)+fact[1])...)
	}
	lines = append(lines, "")
	sent := strs.Count(int(s.GetSent()), "observation") + " taken, " + strs.Number(float64(s.GetRefused())) + " refused, " +
		strs.Number(float64(s.GetDropped())) + " dropped unsent"
	lines = append(lines, wrap(render.Dim("Since icebath started: ", t)+sent)...)
	if last := timeOf(s.GetLast()); !last.IsZero() {
		lines = append(lines, render.Dim("Last taken: ", t)+render.Relative(last))
	}
	if waiting := s.GetWaiting() + s.GetRetrying(); waiting > 0 {
		lines = append(lines, render.Dim("Waiting: ", t)+strs.Count(int(waiting), "observation"))
	}
	if s.GetSpooled() > 0 {
		lines = append(lines, render.Warm("Kept on disk for the next start: "+strs.Count(int(s.GetSpooled()), "batch"), t))
	}
	if s.GetFailure() != "" {
		lines = append(lines, wrap(render.Warm("The last try failed: "+s.GetFailure(), t))...)
	}
	for _, problem := range s.GetProblems() {
		lines = append(lines, wrap(render.Bad(problem, t))...)
	}
	for _, warning := range s.GetWarnings() {
		lines = append(lines, wrap(render.Warm(warning, t))...)
	}
	if s.GetOn() && !s.GetRunning() {
		lines = append(lines, wrap(render.Warm("The service that sends the traces does not run in this icebath. Bring it up with /services up "+
			"langfuse.", t))...)
	}
	if p.said != "" {
		said := render.Good(p.said, t)
		if !p.saidWell {
			said = render.Bad(p.said, t)
		}
		lines = append(lines, "")
		lines = append(lines, wrap(said)...)
	}
	return lines
}

// Reads how the traces stand
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			if err == nil {
				p.standing = got.GetStanding()
			}
			return nil
		}
	})
}

// Reads how the traces stand every little while, while the page is in view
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

// Turns sending on or off, asking first: turning it on says what leaves this computer and to where
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetEnabled()
	question := cards.Question{Text: "Stop sending the traces of this profile to " + p.standing.GetAddress() + "?", Verb: "Turn off"}
	busy := "Turning it off..."
	if on {
		question = cards.Question{Text: "Send the prompts, replies, tool calls and results of this profile's sessions to " + p.standing.GetAddress() +
			", carrying " + p.standing.GetCarried() + "?", Verb: "Turn on"}
		busy = "Turning it on..."
	}
	card.Confirm(question, func() tea.Cmd {
		p.hub.Busy(busy)
		return tui.Call(p.hub, func() (*langfusev1.ChangeResponse, error) {
			return p.service.Switch(p.kit.Env.Ctx, &langfusev1.SwitchRequest{Profile: p.profile, On: on})
		}, func(changed *langfusev1.ChangeResponse) tea.Cmd {
			p.standing = changed.GetStanding()
			p.said, p.saidWell = changed.GetMessage(), true
			return p.hub.Done(strings.SplitN(changed.GetMessage(), ". ", 2)[0] + ".")
		})
	})
	return nil
}

// Sends a test trace and says how it went
func (p *page) test(*cards.Page) tea.Cmd {
	p.hub.Busy("Sending a test trace...")
	return tui.Call(p.hub, func() (*langfusev1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
	}, func(tested *langfusev1.TestResponse) tea.Cmd {
		p.said, p.saidWell = tested.GetMessage(), tested.GetOk()
		if !tested.GetOk() {
			return tea.Batch(p.hub.Fail("Langfuse did not take the test trace."), p.load())
		}
		return tea.Batch(p.hub.Done("Langfuse took the test trace."), p.load())
	})
}

// Sends the traces that wait now
func (p *page) flush(*cards.Page) tea.Cmd {
	p.hub.Busy("Sending the traces that wait...")
	return tui.Call(p.hub, func() (*langfusev1.ChangeResponse, error) {
		return p.service.Flush(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
	}, func(flushed *langfusev1.ChangeResponse) tea.Cmd {
		p.standing = flushed.GetStanding()
		p.said, p.saidWell = flushed.GetMessage(), flushed.GetStanding().GetFailure() == ""
		return p.hub.Done(flushed.GetMessage())
	})
}

// Opens the settings of Langfuse for the profile of the page
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, langfuseconfig.Key)))
}
