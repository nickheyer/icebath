package app

import (
	"cmp"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	googlemeetv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1/googlemeetv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the TUI screen ID for Google Meet.
const Screen = "meet"

const pageContext = "meet"

// Polling interval for active call status updates.
const refresh = 2 * time.Second

// Number of recent transcript lines displayed on the main page.
const shownLines = 8

var pageKeys = []keys.Action{
	{ID: "meet.join", Context: pageContext, Label: "join", Doc: "Join a Google Meet call", Default: []string{"j"}},
	{ID: "meet.say", Context: pageContext, Label: "say", Doc: "Speak in the active call"},
	{ID: "meet.leave", Context: pageContext, Label: "leave", Doc: "Leave the active call", Default: []string{"l"}},
	{ID: "meet.transcript", Context: pageContext, Label: "transcript", Doc: "View the full transcript", Default: []string{"t"}},
	{ID: "meet.calls", Context: pageContext, Label: "calls", Doc: "List recorded calls", Default: []string{"c"}},
	{ID: "meet.signin", Context: pageContext, Label: "sign in", Doc: "Sign in to Google in the bot browser", Default: []string{"i"}},
	{ID: "meet.signed", Context: pageContext, Label: "done", Doc: "Confirm Google sign-in completed", Default: []string{"d"}},
	{ID: "meet.signout", Context: pageContext, Label: "sign out", Doc: "Clear saved Google sign-in", Default: []string{"o"}},
	{ID: "meet.settings", Context: pageContext, Label: "settings", Doc: "Open Google Meet settings", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := googlemeetv1connect.NewMeetServiceClient(conn)
	values := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   85,
		Title:   "Google Meet",
		Short:   "Join and transcribe calls with a bot",
		Slash:   []string{"meet"},
		Usage:   "[@profile] [join <address>|say <text>|transcript|leave|calls|signin|signed|signout]",
		Actions: pageKeys,
		Where:   map[string]string{pageContext: "Google Meet"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, values: values, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// page manages the Google Meet status screen for a profile.
type page struct {
	kit     *tui.Kit
	service googlemeetv1connect.MeetServiceClient
	values  configv1connect.ConfigServiceClient
	// Target profile name, or empty to use the active profile.
	profile string
	// Target peer node running the call, or empty to run on the local host.
	node string
	hub  *cards.Hub
	card *cards.Page
	// Cached call status, recent transcript lines, fetch error, and polling state.
	status   *googlemeetv1.StatusResponse
	lines    []string
	err      error
	loaded   bool
	watching bool
}

func (p *page) open(line string) tea.Cmd {
	p.card = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Google Meet",
		Key:     Screen,
		Lines:   p.view,
		Context: pageContext,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"meet.join":       func(*cards.Page) tea.Cmd { return p.join() },
			"meet.say":        func(*cards.Page) tea.Cmd { return p.say() },
			"meet.leave":      p.leave,
			"meet.transcript": func(*cards.Page) tea.Cmd { return p.transcript() },
			"meet.calls":      func(*cards.Page) tea.Cmd { return p.calls() },
			"meet.signin":     func(*cards.Page) tea.Cmd { return p.signin() },
			"meet.signed":     func(*cards.Page) tea.Cmd { return p.signed() },
			"meet.signout":    p.signout,
			"meet.settings":   func(*cards.Page) tea.Cmd { return p.settings() },
		},
		Hints: p.hints,
	})
	hub, cmd := p.kit.Show(Screen, p.card)
	p.hub = hub
	p.hub.Busy("Loading call status...")
	cmds := []tea.Cmd{cmd, p.load(), p.watch()}
	if line != "" {
		cmds = append(cmds, p.command(line))
	}
	return tea.Batch(cmds...)
}

// call returns the latest call from status, or nil.
func (p *page) call() *googlemeetv1.Call {
	return p.status.GetCall()
}

// live reports whether the bot is currently active in or joining a call.
func (p *page) live() bool {
	call := p.call()
	return call != nil && call.GetState() != "left"
}

// hints returns contextual footer actions for the current call and sign-in state.
func (p *page) hints(*cards.Page) []wm.Hint {
	var out []wm.Hint
	if p.live() {
		if p.call().GetMode() == meetconfig.Speak {
			out = append(out, wm.Hint{Action: "meet.say", Label: "say"})
		}
		out = append(out, wm.Hint{Action: "meet.leave", Label: "leave"})
	} else {
		out = append(out, wm.Hint{Action: "meet.join", Label: "join"})
	}
	if p.call() != nil {
		out = append(out, wm.Hint{Action: "meet.transcript", Label: "transcript"})
	}
	out = append(out, wm.Hint{Action: "meet.calls", Label: "calls"})
	standing := p.status.GetStanding()
	switch {
	case standing.GetSigning():
		out = append(out, wm.Hint{Action: "meet.signed", Label: "done"})
	case standing.GetSignedIn():
		out = append(out, wm.Hint{Action: "meet.signout", Label: "sign out"})
	default:
		out = append(out, wm.Hint{Action: "meet.signin", Label: "sign in"})
	}
	return append(out, wm.Hint{Action: "meet.settings", Label: "settings"})
}

// timeOf converts a protobuf timestamp to time.Time, returning zero when nil.
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// stateOf formats a call state for display.
func stateOf(call *googlemeetv1.Call) string {
	switch call.GetState() {
	case "waiting":
		return "Waiting for an icebath instance"
	case "joining":
		return "Joining"
	case "lobby":
		return "Waiting for admission"
	case "in_call":
		return "In the call"
	case "left":
		return "Left"
	}
	return call.GetState()
}

// view renders the current call status, recent transcript lines, and local bot state.
func (p *page) view(w int) []string {
	t := p.kit.Env.Theme
	switch {
	case !p.loaded:
		return nil
	case p.status == nil:
		return []string{render.Dim(tui.Waiting(p.loaded, p.err, ""), t)}
	}
	var head []string
	var facts []render.Fact
	var after, said []string
	call := p.call()
	if call == nil {
		head = append(head, render.Dim(t.Glyphs.Hollow+" No call yet", t))
	} else {
		top := render.CleanLine(stateOf(call)) + ": " + render.CleanLine(call.GetUrl())
		switch call.GetState() {
		case "in_call":
			head = append(head, render.Good(t.Glyphs.Live+" "+top, t))
		case "left":
			head = append(head, render.Dim(t.Glyphs.Hollow+" "+top, t))
		default:
			head = append(head, render.Warm(t.Glyphs.Warn+" "+top, t))
		}
		facts = append(facts, render.Fact{Label: "Name", Value: render.CleanLine(call.GetName())})
		switch state := call.GetState(); {
		case p.status.GetNode() != "":
			facts = append(facts, render.Fact{Label: "Peer", Value: render.CleanLine(p.status.GetNode())})
		case state != "left" && state != "waiting" && !p.status.GetStanding().GetDriving() && call.GetPid() > 0:
			// Call is driven by another local icebath process.
			runner := "another icebath"
			if call.GetServer() {
				runner = "icebath server"
			}
			facts = append(facts, render.Fact{Label: "Run by", Value: runner + ", process " + strconv.Itoa(int(call.GetPid()))})
		}
		mode := "Listens, with its microphone off"
		if call.GetMode() == meetconfig.Speak {
			mode = "Listens and speaks"
			switch call.GetRoute() {
			case meetconfig.Page:
				mode += " through the call page"
			case meetconfig.Device:
				mode += " through " + render.CleanLine(call.GetDevice())
			}
			mode += ", " + strs.Count(int(call.GetSpoken()), "utterance") + " spoken"
			if last := timeOf(call.GetLastSpoke()); !last.IsZero() {
				mode += ", last " + strs.Relative(last)
			}
			if call.GetState() == "in_call" && !call.GetSpeakReady() {
				mode += ", voice not ready yet"
			}
		}
		facts = append(facts, render.Fact{Label: "Mode", Value: mode})
		if joined := timeOf(call.GetJoined()); !joined.IsZero() && call.GetState() == "in_call" {
			facts = append(facts, render.Fact{Label: "Admitted", Value: strs.Relative(joined)})
		}
		// Show captioning and chat-announcement progress while in a call.
		if call.GetState() == "in_call" {
			captions := "On"
			if !call.GetCaptioning() {
				captions = "Not enabled yet"
			}
			introduced := "Sent introduction"
			if !call.GetAnnounced() {
				introduced = "Pending"
			}
			facts = append(facts, render.Fact{Label: "Captions", Value: captions}, render.Fact{Label: "In the chat", Value: introduced})
			if call.GetMode() == meetconfig.Speak {
				facts = append(facts, render.Fact{Label: "Microphone", Value: render.CleanLine(call.GetMic())})
			}
		}
		facts = append(facts, render.Fact{Label: "Transcribed", Value: strs.Count(int(call.GetLines()), "line")})
		if last := timeOf(call.GetLastCaption()); !last.IsZero() {
			facts = append(facts, render.Fact{Label: "Last caption", Value: strs.Relative(last)})
		}
		if cut := timeOf(call.GetBargedIn()); !cut.IsZero() {
			facts = append(facts, render.Fact{Label: "Interrupted", Value: "By another speaker, " + strs.Relative(cut)})
		}
		if call.GetResumed() > 0 {
			facts = append(facts, render.Fact{Label: "Resumed", Value: "By another instance " + strs.Count(int(call.GetResumed()), "time")})
		}
		if ended := timeOf(call.GetEnded()); !ended.IsZero() && call.GetState() == "left" {
			facts = append(facts, render.Fact{Label: "Ended", Value: strs.Relative(ended)})
		}
		if call.GetReason() != "" {
			facts = append(facts, render.Fact{Label: "End reason", Value: strs.Capital(render.CleanLine(words.Reason(call.GetReason())))})
		}
		if call.GetSummaryOwed() {
			facts = append(facts, render.Fact{Label: "Summary", Value: "Being written"})
		} else {
			facts = append(facts, render.Fact{Label: "Summary", Value: render.CleanLine(call.GetSummarySaid())})
		}
		facts = append(facts, render.Fact{Label: "Transcript", Value: render.CleanLine(call.GetTranscriptPath())})
		if errText := render.CleanLine(call.GetError()); errText != "" {
			after = append(after, render.Warm(errText, t))
		}
		if saidText := render.CleanLine(p.status.GetSaid()); saidText != "" {
			after = append(after, render.Warm(saidText, t))
		}
		said = p.lines
	}
	standing := p.status.GetStanding()
	identity := "Joins as a guest"
	switch {
	case standing.GetSigning():
		identity = "Browser open for Google sign-in"
	case standing.GetSignedIn() && standing.GetIdentity() == "signed_in":
		identity = "Joins with Google account"
	case standing.GetSignedIn():
		identity = "Signed in (configured to join as guest)"
	}
	if at := timeOf(standing.GetSignedAt()); standing.GetSignedIn() && !standing.GetSigning() && !at.IsZero() {
		identity += ", signed in " + strs.Relative(at)
	}
	speaking := "A virtual microphone is ready"
	if missing := render.CleanLine(standing.GetDeviceMissing()); missing != "" {
		speaking = "Through the call page. " + missing
	}
	peers := make([]string, len(standing.GetPeers()))
	for i, peer := range standing.GetPeers() {
		peers[i] = render.CleanLine(peer)
	}
	bot := render.Facts([]render.Fact{{Label: "Account", Value: identity}, {Label: "Speaking", Value: speaking},
		{Label: "Peers", Value: strs.And(peers)}}, w, t)
	if !standing.GetLaunches() {
		bot = append(bot, render.Warm("No browser can be started here, so the bot can only join calls on a peer. Turn the browser tools on to "+
			"run it here.", t))
	}
	for _, followed := range standing.GetFollowed() {
		line := "Following " + render.CleanLine(followed.GetUrl()) + " on " + render.CleanLine(followed.GetPeer()) + " for its summary"
		if prob := render.CleanLine(followed.GetProblem()); prob != "" {
			line += ". " + prob
		}
		bot = append(bot, render.Dim(line, t))
	}
	if unserved := render.CleanLine(standing.GetUnserved()); unserved != "" {
		bot = append(bot, render.Warm(unserved, t))
	}
	if !standing.GetFromChats() {
		bot = append(bot, render.Dim("Chat apps can only read the call status.", t))
	}
	return render.Blocks(head, render.Facts(facts, w, t), after, render.Section("Recent transcript", said, t), render.Section("Bot status", bot, t))
}

// load fetches call status and recent transcript lines, displaying a toast only on the first error.
func (p *page) load() tea.Cmd {
	node := p.node
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &googlemeetv1.NodeRequest{Profile: p.profile, Node: node})
		var said []string
		if err == nil && got.GetCall() != nil {
			if read, err := p.service.Transcript(p.kit.Env.Ctx, &googlemeetv1.TranscriptRequest{Profile: p.profile, Node: got.GetNode(),
				Id: got.GetCall().GetId(), Last: shownLines}); err == nil {
				for _, line := range read.GetLines() {
					said = append(said, render.CleanLine(line))
				}
			}
		}
		return func() tea.Cmd {
			if !p.loaded {
				p.hub.Quiet()
			}
			told := err != nil && p.err == nil
			p.loaded, p.err = true, err
			if err == nil {
				p.status, p.lines = got, said
				// Pin p.node to the peer selected by auto.
				if p.node == node {
					p.node = got.GetNode()
				}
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
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting():
			return p.tick()
		}
		return tea.Batch(p.load(), p.tick())
	})
}

// command executes a /meet subcommand and updates the target peer if prefixed with @peer.
func (p *page) command(line string) tea.Cmd {
	return tui.Call(p.hub, func() (*googlemeetv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &googlemeetv1.CommandRequest{Profile: p.profile, Line: line})
	}, func(response *googlemeetv1.CommandResponse) tea.Cmd {
		if first, _, _ := strings.Cut(line, " "); strings.HasPrefix(first, "@") {
			p.node = strings.TrimPrefix(first, "@")
		}
		said := strings.TrimSpace(render.Clean(response.GetSaid()))
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		return tea.Batch(p.hub.Push(p.text("/meet "+line, strings.Split(said, "\n"))), p.load())
	})
}

// text builds a simple scrollable text page.
func (p *page) text(title string, lines []string) *cards.Page {
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: render.CleanLine(title), Key: Screen + ":said", Lines: func(int) []string { return lines }})
}

// join loads Meet defaults and opens the join-call form.
func (p *page) join() tea.Cmd {
	if p.live() {
		return p.hub.Fail("The bot is already in a call. Press l to leave it first.")
	}
	p.hub.Busy("Loading settings...")
	return tui.Call(p.hub, func() (map[string]string, error) {
		read := map[string]string{}
		for _, key := range []string{meetconfig.Mode, meetconfig.Duration, meetconfig.Deliver} {
			got, err := p.values.Get(p.kit.Env.Ctx, &configv1.GetRequest{Key: key, Profile: p.profile})
			if err != nil {
				return nil, err
			}
			var held any
			yaml.Unmarshal([]byte(got.GetSetting().GetValue()), &held)
			read[key] = strings.TrimSpace(cast.ToString(held))
		}
		return read, nil
	}, func(read map[string]string) tea.Cmd {
		p.hub.Quiet()
		return p.joinForm(read)
	})
}

// joinForm displays the form to join a Google Meet call.
func (p *page) joinForm(read map[string]string) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Join a call",
		Intro: []string{"Joins the call and transcribes from captions."},
		Fields: []cards.Field{
			{ID: "url", Label: "Address", Required: true, Help: "Full Google Meet URL."},
			{ID: "mode", Label: "Mode", Kind: cards.FieldChoice, Value: read[meetconfig.Mode], Choices: []cards.Choice{
				{Value: meetconfig.Transcribe, Label: "Listen", Meaning: "Transcribes with its microphone off"},
				{Value: meetconfig.Speak, Label: "Listen and speak", Meaning: "Also speaks on request, in the profile's voice"}}},
			{ID: "duration", Label: "Duration limit", Value: spelled(read[meetconfig.Duration]), Help: "A number with s, m or h."},
			{ID: "deliver", Label: "Summary to", Value: read[meetconfig.Deliver], More: true, Help: "Destinations in scheduled-job syntax."},
			{ID: "node", Label: "Peer", More: true, Help: "A peer name from /peers to run the bot on, or auto."},
		},
		Submit: "Join",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			// Empty duration overrides the configured default with an unlimited duration.
			request := &googlemeetv1.JoinRequest{Profile: p.profile, Url: strings.TrimSpace(values["url"]), Mode: values["mode"],
				Duration: cmp.Or(strings.TrimSpace(values["duration"]), "none"), Deliver: strings.TrimSpace(values["deliver"]),
				Node: strings.TrimSpace(values["node"])}
			p.hub.Busy("Joining call...")
			return send(p.hub, f, func() (*googlemeetv1.CallResponse, error) {
				return p.service.Join(p.kit.Env.Ctx, request)
			}, func(joined *googlemeetv1.CallResponse) tea.Cmd {
				// Follow whichever peer auto-routing selected.
				p.node = joined.GetNode()
				said := "Joining " + joined.GetCall().GetUrl() + "."
				if p.node != "" {
					said = "Joining " + joined.GetCall().GetUrl() + " on " + p.node + "."
				}
				if joined.GetSaid() != "" {
					said += " " + joined.GetSaid()
				}
				return tea.Batch(p.hub.PopTo(p.card), p.hub.Done(said), p.load())
			})
		},
	})
	return p.hub.Push(form)
}

// spelled formats a duration string like "1h30m", returning "" for zero or invalid values.
func spelled(stored string) string {
	length, ok := config.Length(stored, time.Second)
	if !ok || length <= 0 {
		return ""
	}
	out := length.String()
	for _, zero := range []string{"0s", "0m"} {
		if trimmed := strings.TrimSuffix(out, zero); trimmed != out && (strings.HasSuffix(trimmed, "m") || strings.HasSuffix(trimmed, "h")) {
			out = trimmed
		}
	}
	return out
}

// send submits an async form action and toggles the form's busy indicator.
func send[R any](hub *cards.Hub, form *cards.Form, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	form.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			return then(result)
		}
	})
}

// say opens a form to speak text in the active call.
func (p *page) say() tea.Cmd {
	if !p.live() || p.call().GetMode() != meetconfig.Speak {
		return p.hub.Fail("Join a call with speaking enabled first.")
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Speak in call",
		Fields: []cards.Field{{ID: "text", Label: "Say", Required: true, Help: "Text to speak aloud in the call."}},
		Submit: "Say",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			request := &googlemeetv1.SayRequest{Profile: p.profile, Node: p.status.GetNode(), Text: strings.TrimSpace(values["text"])}
			return send(p.hub, f, func() (*googlemeetv1.SaidResponse, error) {
				return p.service.Say(p.kit.Env.Ctx, request)
			}, func(said *googlemeetv1.SaidResponse) tea.Cmd {
				return tea.Batch(p.hub.PopTo(p.card), p.hub.Done(said.GetSaid()), p.load())
			})
		},
	})
	return p.hub.Push(form)
}

// leave confirms and instructs the bot to leave the active call.
func (p *page) leave(card *cards.Page) tea.Cmd {
	if !p.live() {
		return p.hub.Fail("The bot isn't in a call.")
	}
	card.Confirm(cards.Question{Text: "Leave " + p.call().GetUrl() + "?", Verb: "Leave"}, func() tea.Cmd {
		p.hub.Busy("Leaving...")
		request := &googlemeetv1.NodeRequest{Profile: p.profile, Node: p.status.GetNode()}
		return tui.Call(p.hub, func() (*googlemeetv1.CallResponse, error) {
			return p.service.Leave(p.kit.Env.Ctx, request)
		}, func(left *googlemeetv1.CallResponse) tea.Cmd {
			said := "Leaving the call within a few seconds."
			// If the call is not running locally, exit immediately to match /meet leave.
			if left.GetCall().GetState() == "left" {
				said = "Call was not running locally and has been marked left."
			}
			return tea.Batch(p.hub.Done(said), p.load())
		})
	})
	return nil
}

// transcript fetches and displays the full call transcript.
func (p *page) transcript() tea.Cmd {
	call := p.call()
	if call == nil {
		return p.hub.Fail("The bot has not been in a call yet.")
	}
	request := &googlemeetv1.TranscriptRequest{Profile: p.profile, Node: p.status.GetNode(), Id: call.GetId()}
	return tui.Call(p.hub, func() (*googlemeetv1.TranscriptResponse, error) {
		return p.service.Transcript(p.kit.Env.Ctx, request)
	}, func(read *googlemeetv1.TranscriptResponse) tea.Cmd {
		raw := read.GetLines()
		lines := make([]string, 0, len(raw))
		for _, line := range raw {
			lines = append(lines, render.CleanLine(line))
		}
		if len(lines) == 0 {
			lines = []string{"The transcript is empty."}
		}
		return p.hub.Push(p.text("Transcript of "+call.GetUrl(), lines))
	})
}

// calls fetches and displays recorded calls from the active peer.
func (p *page) calls() tea.Cmd {
	request := &googlemeetv1.NodeRequest{Profile: p.profile, Node: p.node}
	return tui.Call(p.hub, func() (*googlemeetv1.CallsResponse, error) {
		return p.service.Calls(p.kit.Env.Ctx, request)
	}, func(kept *googlemeetv1.CallsResponse) tea.Cmd {
		calls := kept.GetCalls()
		return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Bot calls", Key: Screen + ":calls", Lines: func(w int) []string {
			t := p.kit.Env.Theme
			if len(calls) == 0 {
				return []string{"The bot has not been in a call yet."}
			}
			var blocks [][]string
			for _, call := range calls {
				state := render.CleanLine(stateOf(call))
				if call.GetState() == "left" && call.GetReason() != "" {
					state += ": " + render.CleanLine(words.Reason(call.GetReason()))
				}
				blocks = append(blocks, append([]string{render.Heading(render.CleanLine(call.GetUrl()), t)}, render.Facts([]render.Fact{
					{Label: "Requested", Value: timeOf(call.GetAsked()).Local().Format("2006-01-02 15:04")}, {Label: "State", Value: state},
					{Label: "Transcribed", Value: strs.Count(int(call.GetLines()), "line")},
					{Label: "Summary", Value: render.CleanLine(call.GetSummarySaid())}}, w, t)...))
			}
			return render.Blocks(blocks...)
		}}))
	})
}

// signin launches the bot browser for Google sign-in.
func (p *page) signin() tea.Cmd {
	p.hub.Busy("Opening browser...")
	return tui.Call(p.hub, func() (*googlemeetv1.SignInResponse, error) {
		return p.service.SignIn(p.kit.Env.Ctx, &googlemeetv1.ProfileRequest{Profile: p.profile})
	}, func(signing *googlemeetv1.SignInResponse) tea.Cmd {
		if p.status != nil {
			p.status.Standing = signing.GetStanding()
		}
		return p.hub.Done(signing.GetSaid())
	})
}

// signed finishes the sign-in flow and checks whether Google auth succeeded.
func (p *page) signed() tea.Cmd {
	p.hub.Busy("Verifying sign-in...")
	return tui.Call(p.hub, func() (*googlemeetv1.SignInResponse, error) {
		return p.service.SignedIn(p.kit.Env.Ctx, &googlemeetv1.ProfileRequest{Profile: p.profile})
	}, func(signed *googlemeetv1.SignInResponse) tea.Cmd {
		if p.status != nil {
			p.status.Standing = signed.GetStanding()
		}
		if !signed.GetSignedIn() {
			return p.hub.Fail(signed.GetSaid())
		}
		return p.hub.Done(signed.GetSaid())
	})
}

// signout confirms and clears the saved Google sign-in.
func (p *page) signout(card *cards.Page) tea.Cmd {
	card.Confirm(cards.Question{Text: "Forget the bot's Google sign-in? After that it joins calls as a guest.", Verb: "Sign out",
		Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Signing out...")
		return tui.Call(p.hub, func() (*googlemeetv1.SignInResponse, error) {
			return p.service.SignOut(p.kit.Env.Ctx, &googlemeetv1.ProfileRequest{Profile: p.profile})
		}, func(out *googlemeetv1.SignInResponse) tea.Cmd {
			if p.status != nil {
				p.status.Standing = out.GetStanding()
			}
			return p.hub.Done(out.GetSaid())
		})
	})
	return nil
}

// settings opens the Google Meet settings screen for p.profile.
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, meetconfig.Key)))
}
