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

// refresh is the polling interval while the Langfuse screen is open.
const refresh = 3 * time.Second

var pageKeys = []keys.Action{
	{ID: "langfuse.switch", Context: pageContext, Label: "toggle", Doc: "Enable or disable Langfuse trace export", Default: []string{"o"}},
	{ID: "langfuse.test", Context: pageContext, Label: "test", Doc: "Send a test trace to Langfuse", Default: []string{"t"}},
	{ID: "langfuse.flush", Context: pageContext, Label: "send", Doc: "Flush queued traces now", Default: []string{"f"}},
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

// page renders Langfuse status for a single profile and polls for updates.
type page struct {
	kit     *tui.Kit
	service langfusev1connect.LangfuseServiceClient
	// Target profile name, or empty to use the active profile.
	profile string
	hub     *cards.Hub
	card    *cards.Page
	// Latest fetched status and read error.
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
	p.hub.Busy("Loading Langfuse status...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// timeOf converts a protobuf timestamp to time.Time, returning the zero time if nil.
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// yes formats a boolean as Yes or No.
func yes(on bool) string {
	if on {
		return "Yes"
	}
	return "No"
}

// lines builds the Langfuse screen content blocks for width w.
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
		state = render.Bad(t.Glyphs.Fail+" On (keys rejected)", t)
	case s.GetOn() && s.GetFailure() != "":
		state = render.Warm(t.Glyphs.Warn+" On (export failing)", t)
	case s.GetOn():
		state = render.Good(t.Glyphs.Live+" On, exporting to "+s.GetAddress(), t)
	case s.GetEnabled():
		state = render.Warm(t.Glyphs.Warn+" On (export paused)", t)
	default:
		state = render.Dim(t.Glyphs.Hollow+" Off", t)
	}
	if !s.GetOn() && s.GetOff() != "" {
		state += render.Dim(" · "+s.GetOff(), t)
	}
	lines := []string{state}
	leaves := s.GetLeaves()
	if !s.GetEnabled() {
		leaves = "When enabled, session prompts, replies, tool calls, and results are sent to " +
			s.GetAddress() + " (" + s.GetCarried() + ")."
	}
	// Mask configured secret keys.
	secret := ""
	if s.GetSecretKeySet() {
		secret = "••••••••"
	}
	settings := render.Facts([]render.Fact{{Label: "Address", Value: s.GetAddress()},
		{Label: "Public key", Value: strings.TrimSpace(s.GetPublicKey())}, {Label: "Secret key", Value: secret},
		{Label: "Content", Value: strs.Full(s.GetCarried())},
		{Label: "Sample rate", Value: strconv.FormatFloat(s.GetSampleRate()*100, 'f', -1, 64) + "%"},
		{Label: "Include user IDs", Value: yes(s.GetEndUser())}, {Label: "Images", Value: yes(s.GetMedia())},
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
	// Counters reflect activity since icebath started.
	counts := render.Facts([]render.Fact{{Label: "Accepted", Value: strs.Count(int(s.GetSent()), "observation")},
		{Label: "Rejected", Value: strs.Number(float64(s.GetRefused()))}, {Label: "Dropped", Value: strs.Number(float64(s.GetDropped()))},
		{Label: "Last accepted", Value: last}, {Label: "Queued", Value: waiting}, {Label: "Spooled on disk", Value: spooled}}, w, t)
	var trouble []string
	if s.GetFailure() != "" {
		trouble = append(trouble, render.Warm("Last export error: "+s.GetFailure(), t))
	}
	for _, problem := range s.GetProblems() {
		trouble = append(trouble, render.Bad(problem, t))
	}
	for _, warning := range s.GetWarnings() {
		trouble = append(trouble, render.Warm(warning, t))
	}
	if s.GetOn() && !s.GetRunning() {
		trouble = append(trouble, render.Warm("The Langfuse export service is stopped. Start it with /services up langfuse.", t))
	}
	return render.Blocks(lines, []string{leaves}, settings, counts, trouble)
}

// load fetches trace status and shows an error toast only on initial or newly failing reads.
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

// watch starts periodic status polling while the page remains visible.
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

// toggle prompts for confirmation and enables or disables trace export.
func (p *page) toggle(card *cards.Page) tea.Cmd {
	if p.standing == nil || p.hub.Waiting() {
		return nil
	}
	on := !p.standing.GetEnabled()
	question := cards.Question{Text: "Stop exporting traces for this profile to " + p.standing.GetAddress() + "?", Verb: "Disable"}
	busy := "Disabling Langfuse..."
	if on {
		question = cards.Question{Text: "Send session prompts, replies, tool calls, and results for this profile to " + p.standing.GetAddress() +
			" (" + p.standing.GetCarried() + ")?", Verb: "Enable"}
		busy = "Enabling Langfuse..."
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

// test sends a test trace and reports the result in a toast.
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

// flush triggers immediate export of queued traces.
func (p *page) flush(*cards.Page) tea.Cmd {
	p.hub.Busy("Flushing queued traces...")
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

// settings opens Langfuse configuration for the current profile.
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, langfuseconfig.Key)))
}
