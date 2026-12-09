package app

import (
	"cmp"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Langfuse traces screen ID
const Screen = "langfuse"

const pageContext = "langfuse"

// How often the page reads the trace status while it is shown
const refresh = 3 * time.Second

var pageKeys = []keys.Action{
	{ID: "langfuse.switch", Context: pageContext, Label: "toggle", Doc: "Turn sending the traces to Langfuse on or off", Default: []string{"o"}},
	{ID: "langfuse.test", Context: pageContext, Label: "test", Doc: "Send a test trace to Langfuse", Default: []string{"t"}},
	{ID: "langfuse.flush", Context: pageContext, Label: "send", Doc: "Send the traces that wait now", Default: []string{"f"}},
	{ID: "langfuse.settings", Context: pageContext, Label: "settings", Doc: "Open the Langfuse settings", Default: []string{"s"}},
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
		Short:   "Configure Langfuse tracing",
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

// Trace status page for one profile, read again while it is shown
type page struct {
	kit     *tui.Kit
	service langfusev1connect.LangfuseServiceClient
	// Profile shown on the page, or the profile in use when empty
	profile string
	hub     *cards.Hub
	card    *cards.Page
	// Trace status from the last good read, and the last read error
	standing *langfusev1.Standing
	err      error
	loaded   bool
	watching bool
}

func (p *page) open() tea.Cmd {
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
			turn := "enable"
			if p.standing.GetEnabled() {
				turn = "disable"
			}
			return []wm.Hint{{Action: "langfuse.switch", Label: turn}, {Action: "langfuse.test", Label: "test"},
				{Action: "langfuse.flush", Label: "send"}, {Action: "langfuse.settings", Label: "settings"}}
		},
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	p.hub.Busy("Reading the trace status...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// Converts a stamp to a time, giving the zero time for a nil stamp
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

// Page lines at width w: the sending state on one line, what leaves and its destination, the settings, the sending counts and what keeps
// sending from working, each a block of text or kit facts. The page is blank while the hub's foot shows the first read's spinner, and
// shows the kit's static failed text when no read has succeeded
func (p *page) lines(w int) []string {
	t := p.kit.Env.Theme
	switch {
	case !p.loaded:
		return nil
	case p.standing == nil:
		return []string{render.Dim(tui.Waiting(p.loaded, p.err, ""), t)}
	}
	s := p.standing
	state := ""
	switch {
	case s.GetOn() && s.GetKeysRefused():
		state = render.Bad(t.Glyphs.Fail+" On, and Langfuse refused the keys", t)
	case s.GetOn() && s.GetFailure() != "":
		state = render.Warm(t.Glyphs.Warn+" On, and sending fails", t)
	case s.GetOn():
		state = render.Good(t.Glyphs.Live+" On, sending to "+s.GetAddress(), t)
	case s.GetEnabled():
		state = render.Warm(t.Glyphs.Warn+" On, and nothing is sent", t)
	default:
		state = render.Dim(t.Glyphs.Hollow+" Off", t)
	}
	if !s.GetOn() && s.GetOff() != "" {
		state += render.Dim(" · "+s.GetOff(), t)
	}
	lines := []string{state}
	leaves := s.GetLeaves()
	if !s.GetEnabled() {
		leaves = "Once it is on, this profile's session prompts, replies, tool calls and tool results leave this computer for " +
			s.GetAddress() + ", with " + s.GetCarried() + "."
	}
	// A stored secret shows dots, like every secret
	secret := ""
	if s.GetSecretKeySet() {
		secret = "••••••••"
	}
	settings := render.Facts([]render.Fact{{Label: "Address", Value: s.GetAddress()},
		{Label: "Public key", Value: strings.TrimSpace(s.GetPublicKey())}, {Label: "Secret key", Value: secret},
		{Label: "Content", Value: strs.Full(s.GetCarried())},
		{Label: "Share traced", Value: strconv.FormatFloat(s.GetSampleRate()*100, 'f', -1, 64) + "%"},
		{Label: "Sender named", Value: yes(s.GetEndUser())}, {Label: "Images", Value: yes(s.GetMedia())},
		{Label: "Environment", Value: s.GetEnvironment()}, {Label: "Release", Value: s.GetRelease()}}, w, t)
	last, waiting, spooled := "", "", ""
	if at := timeOf(s.GetLast()); !at.IsZero() {
		last = strs.Relative(at)
	}
	if n := s.GetWaiting() + s.GetRetrying(); n > 0 {
		waiting = strs.Count(int(n), "observation")
	}
	if s.GetSpooled() > 0 {
		spooled = render.Warm(strs.Count(int(s.GetSpooled()), "batch"), t)
	}
	// The counts run from icebath's start
	counts := render.Facts([]render.Fact{{Label: "Taken", Value: strs.Count(int(s.GetSent()), "observation")},
		{Label: "Refused", Value: strs.Number(float64(s.GetRefused()))}, {Label: "Dropped unsent", Value: strs.Number(float64(s.GetDropped()))},
		{Label: "Last taken", Value: last}, {Label: "Waiting", Value: waiting}, {Label: "Stored for the next start", Value: spooled}}, w, t)
	var trouble []string
	if s.GetFailure() != "" {
		trouble = append(trouble, render.Warm("The last try failed: "+s.GetFailure(), t))
	}
	for _, problem := range s.GetProblems() {
		trouble = append(trouble, render.Bad(problem, t))
	}
	for _, warning := range s.GetWarnings() {
		trouble = append(trouble, render.Warm(warning, t))
	}
	if s.GetOn() && !s.GetRunning() {
		trouble = append(trouble, render.Warm("The service that sends the traces does not run in this icebath. Bring it up with /services up "+
			"langfuse.", t))
	}
	return render.Blocks(lines, []string{leaves}, settings, counts, trouble)
}

// Reads the trace status. A failed read raises its reason as a toast on the first read and on the first failure after a good read, so
// the watch's reads do not repeat it
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
		return func() tea.Cmd {
			if !p.loaded {
				p.hub.Quiet()
			}
			told := err != nil && p.err == nil
			p.loaded, p.err = true, err
			if err == nil {
				p.standing = got.GetStanding()
			}
			if told {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// Reads the trace status every three seconds while the page is shown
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
	question := cards.Question{Text: "Stop sending the traces of this profile to " + p.standing.GetAddress() + "?", Verb: "Disable"}
	busy := "Turning it off..."
	if on {
		question = cards.Question{Text: "Send the prompts, replies, tool calls and results of this profile's sessions to " + p.standing.GetAddress() +
			", carrying " + p.standing.GetCarried() + "?", Verb: "Enable"}
		busy = "Turning it on..."
	}
	card.Confirm(question, func() tea.Cmd {
		p.hub.Busy(busy)
		return tui.Call(p.hub, func() (*langfusev1.ChangeResponse, error) {
			return p.service.Switch(p.kit.Env.Ctx, &langfusev1.SwitchRequest{Profile: p.profile, On: on})
		}, func(changed *langfusev1.ChangeResponse) tea.Cmd {
			p.standing = changed.GetStanding()
			return p.hub.Done(changed.GetMessage())
		})
	})
	return nil
}

// Sends a test trace and reports the outcome in a toast
func (p *page) test(*cards.Page) tea.Cmd {
	p.hub.Busy("Sending a test trace...")
	return tui.Call(p.hub, func() (*langfusev1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
	}, func(tested *langfusev1.TestResponse) tea.Cmd {
		if !tested.GetOk() {
			return tea.Batch(p.hub.Fail(strings.TrimSpace("Langfuse did not accept the test trace. "+tested.GetMessage())), p.load())
		}
		return tea.Batch(p.hub.Done(cmp.Or(tested.GetMessage(), "Langfuse accepted the test trace.")), p.load())
	})
}

// Sends the traces that wait now
func (p *page) flush(*cards.Page) tea.Cmd {
	p.hub.Busy("Sending the traces that wait...")
	return tui.Call(p.hub, func() (*langfusev1.ChangeResponse, error) {
		return p.service.Flush(p.kit.Env.Ctx, &langfusev1.ProfileRequest{Profile: p.profile})
	}, func(flushed *langfusev1.ChangeResponse) tea.Cmd {
		p.standing = flushed.GetStanding()
		if flushed.GetStanding().GetFailure() != "" {
			return p.hub.Fail(flushed.GetMessage())
		}
		return p.hub.Done(flushed.GetMessage())
	})
}

// Opens the Langfuse settings for the page profile
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, langfuseconfig.Key)))
}
