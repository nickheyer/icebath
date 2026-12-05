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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the bot that sits in Google Meet calls
const Screen = "meet"

const pageContext = "meet"

// How often the page reads how the call stands while it is shown
const refresh = 2 * time.Second

// Lines of what was said the page shows
const shownLines = 8

var pageKeys = []keys.Action{
	{ID: "meet.join", Context: pageContext, Label: "join", Doc: "Have the bot join a Google Meet call", Default: []string{"j"}},
	{ID: "meet.say", Context: pageContext, Label: "say", Doc: "Have the bot say something in its call"},
	{ID: "meet.leave", Context: pageContext, Label: "leave", Doc: "Have the bot leave its call", Default: []string{"l"}},
	{ID: "meet.transcript", Context: pageContext, Label: "transcript", Doc: "Read the call's full transcript", Default: []string{"t"}},
	{ID: "meet.calls", Context: pageContext, Label: "calls", Doc: "List the calls kept", Default: []string{"c"}},
	{ID: "meet.signin", Context: pageContext, Label: "sign in", Doc: "Sign the bot's browser in to Google", Default: []string{"i"}},
	{ID: "meet.signed", Context: pageContext, Label: "done", Doc: "Say you signed in to Google", Default: []string{"d"}},
	{ID: "meet.signout", Context: pageContext, Label: "sign out", Doc: "Forget the bot's Google sign-in", Default: []string{"o"}},
	{ID: "meet.settings", Context: pageContext, Label: "settings", Doc: "Open the Google Meet settings", Default: []string{"s"}},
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

// The page of one profile's bot, read again while it is shown
type page struct {
	kit     *tui.Kit
	service googlemeetv1connect.MeetServiceClient
	values  configv1connect.ConfigServiceClient
	// Profile the page was opened on, the one in use when empty
	profile string
	// Peer the call the page follows runs on, as a join or /meet @peer named it, this computer when empty
	node string
	hub  *cards.Hub
	card *cards.Page
	// How the call and the bot stood as last read, the last lines said, why they could not be read, and when the first read was asked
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
	p.hub.Busy("Reading the bot's call status...")
	cmds := []tea.Cmd{cmd, p.load(), p.watch()}
	if line != "" {
		cmds = append(cmds, p.command(line))
	}
	return tea.Batch(cmds...)
}

// The call as last read, nil for none
func (p *page) call() *googlemeetv1.Call {
	return p.status.GetCall()
}

// Whether the bot is in a call or on its way into one
func (p *page) live() bool {
	call := p.call()
	return call != nil && call.GetState() != "left"
}

// Buttons of the page, as the call and the sign-in stand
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

// Time of a stamp, zero for none
func timeOf(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// How a call stands, in words a user reads
func stateOf(call *googlemeetv1.Call) string {
	switch call.GetState() {
	case "waiting":
		return "Waiting for an icebath to run the bot"
	case "joining":
		return "Joining"
	case "lobby":
		return "Waiting to be let in"
	case "in_call":
		return "In the call"
	case "left":
		return "Left"
	}
	return call.GetState()
}

// view returns the page's lines at width w: the call and its state with its facts, the last lines said, and the bot on this computer, each
// a block of kit facts or a section. The page is blank while the hub's foot shows the first read's spinner, and shows the kit's static
// failed text when no read has succeeded. After a failed read it keeps the last good read.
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
		top := stateOf(call) + ": " + call.GetUrl()
		switch call.GetState() {
		case "in_call":
			head = append(head, render.Good(t.Glyphs.Live+" "+top, t))
		case "left":
			head = append(head, render.Dim(t.Glyphs.Hollow+" "+top, t))
		default:
			head = append(head, render.Warm(t.Glyphs.Warn+" "+top, t))
		}
		facts = append(facts, render.Fact{Label: "Name", Value: call.GetName()})
		switch state := call.GetState(); {
		case p.status.GetNode() != "":
			facts = append(facts, render.Fact{Label: "Peer", Value: p.status.GetNode()})
		case state != "left" && state != "waiting" && !p.status.GetStanding().GetDriving() && call.GetPid() > 0:
			// Another icebath on the server's computer runs the call, which the call's own file records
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
				mode += " through " + call.GetDevice()
			}
			mode += ", " + strs.Count(int(call.GetSpoken()), "thing") + " said so far"
			if last := timeOf(call.GetLastSpoke()); !last.IsZero() {
				mode += ", the last " + render.Relative(last)
			}
			if call.GetState() == "in_call" && !call.GetSpeakReady() {
				mode += ", voice not ready yet"
			}
		}
		facts = append(facts, render.Fact{Label: "Mode", Value: mode})
		if joined := timeOf(call.GetJoined()); !joined.IsZero() && call.GetState() == "in_call" {
			facts = append(facts, render.Fact{Label: "Admitted", Value: render.Relative(joined)})
		}
		// After admission the bot turns on the captions it transcribes, and introduces itself in the call's chat
		if call.GetState() == "in_call" {
			captions := "On"
			if !call.GetCaptioning() {
				captions = "Not on yet, so nothing is transcribed"
			}
			introduced := "Introduced the bot"
			if !call.GetAnnounced() {
				introduced = "Has not introduced the bot yet"
			}
			facts = append(facts, render.Fact{Label: "Captions", Value: captions}, render.Fact{Label: "In the chat", Value: introduced})
			if call.GetMode() == meetconfig.Speak {
				facts = append(facts, render.Fact{Label: "Microphone", Value: call.GetMic()})
			}
		}
		facts = append(facts, render.Fact{Label: "Transcribed", Value: strs.Count(int(call.GetLines()), "line")})
		if last := timeOf(call.GetLastCaption()); !last.IsZero() {
			facts = append(facts, render.Fact{Label: "Last caption", Value: render.Relative(last)})
		}
		if cut := timeOf(call.GetBargedIn()); !cut.IsZero() {
			facts = append(facts, render.Fact{Label: "Cut short", Value: "By a person speaking over it, " + render.Relative(cut)})
		}
		if call.GetResumed() > 0 {
			facts = append(facts, render.Fact{Label: "Taken over", Value: "By another icebath " + strs.Count(int(call.GetResumed()), "time")})
		}
		if ended := timeOf(call.GetEnded()); !ended.IsZero() && call.GetState() == "left" {
			facts = append(facts, render.Fact{Label: "Ended", Value: render.Relative(ended)})
		}
		if call.GetReason() != "" {
			facts = append(facts, render.Fact{Label: "End reason", Value: strs.Capital(words.Reason(call.GetReason()))})
		}
		if call.GetSummaryOwed() {
			facts = append(facts, render.Fact{Label: "Summary", Value: "Being written"})
		} else {
			facts = append(facts, render.Fact{Label: "Summary", Value: call.GetSummarySaid()})
		}
		facts = append(facts, render.Fact{Label: "Transcript", Value: call.GetTranscriptPath()})
		if call.GetError() != "" {
			after = append(after, render.Warm(call.GetError(), t))
		}
		if p.status.GetSaid() != "" {
			after = append(after, render.Warm(p.status.GetSaid(), t))
		}
		said = p.lines
	}
	standing := p.status.GetStanding()
	identity := "Joins as a guest"
	switch {
	case standing.GetSigning():
		identity = "A browser is open to sign in to Google"
	case standing.GetSignedIn() && standing.GetIdentity() == "signed_in":
		identity = "Joins as its browser's Google account"
	case standing.GetSignedIn():
		identity = "Signed in to Google, and set to join as a guest"
	}
	if at := timeOf(standing.GetSignedAt()); standing.GetSignedIn() && !standing.GetSigning() && !at.IsZero() {
		identity += ", signed in " + render.Relative(at)
	}
	speaking := "A virtual microphone is ready"
	if standing.GetDeviceMissing() != "" {
		speaking = "Through the call page. " + standing.GetDeviceMissing()
	}
	bot := render.Facts([]render.Fact{{Label: "Account", Value: identity}, {Label: "Speaking", Value: speaking},
		{Label: "Peers", Value: strs.And(standing.GetPeers())}}, w, t)
	if !standing.GetLaunches() {
		bot = append(bot, render.Warm("No browser can be started here, so the bot can only join calls on a peer. Turn the browser tools on to "+
			"run it here.", t))
	}
	for _, followed := range standing.GetFollowed() {
		line := "Following " + followed.GetUrl() + " on " + followed.GetPeer() + " for its summary"
		if followed.GetProblem() != "" {
			line += ". " + followed.GetProblem()
		}
		bot = append(bot, render.Dim(line, t))
	}
	if standing.GetUnserved() != "" {
		bot = append(bot, render.Warm(standing.GetUnserved(), t))
	}
	if !standing.GetFromChats() {
		bot = append(bot, render.Dim("Chat apps can only read the call status.", t))
	}
	return render.Blocks(head, render.Facts(facts, w, t), after, render.Section("Last said", said, t), render.Section("The bot here", bot, t))
}

// load reads the call and bot status and the call's last transcribed lines, on the peer the call runs on when it runs on one. A failed read
// raises its reason as a toast on the first read and on the first failure after a good read, so the watch's reads do not repeat it.
func (p *page) load() tea.Cmd {
	node := p.node
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := p.service.Status(p.kit.Env.Ctx, &googlemeetv1.NodeRequest{Profile: p.profile, Node: node})
		var said []string
		if err == nil && got.GetCall() != nil {
			if read, err := p.service.Transcript(p.kit.Env.Ctx, &googlemeetv1.TranscriptRequest{Profile: p.profile, Node: got.GetNode(),
				Id: got.GetCall().GetId(), Last: shownLines}); err == nil {
				said = read.GetLines()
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
				// auto is followed as the peer it picked, so every later read asks that one
				if p.node == node {
					p.node = got.GetNode()
				}
			}
			if told {
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Reads how the call stands every little while, while the page is in view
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

// Runs words typed after /meet on the screen: a short answer along the bottom, a longer one on a page of its own. Words that name a peer
// first have the page follow the bot there
func (p *page) command(line string) tea.Cmd {
	return tui.Call(p.hub, func() (*googlemeetv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &googlemeetv1.CommandRequest{Profile: p.profile, Line: line})
	}, func(response *googlemeetv1.CommandResponse) tea.Cmd {
		if first, _, _ := strings.Cut(line, " "); strings.HasPrefix(first, "@") {
			p.node = strings.TrimPrefix(first, "@")
		}
		said := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		return tea.Batch(p.hub.Push(p.text("/meet "+line, strings.Split(said, "\n"))), p.load())
	})
}

// text returns a page of lines, which the page wraps to its width.
func (p *page) text(title string, lines []string) *cards.Page {
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: Screen + ":said", Lines: func(int) []string { return lines }})
}

// join reads the profile's mode, longest call and summary places, then asks for the call to join.
func (p *page) join() tea.Cmd {
	if p.live() {
		return p.hub.Fail("The bot is in a call already. Have it leave first, with l.")
	}
	p.hub.Busy("Reading the Google Meet settings...")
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

// joinForm asks for the call's address, mode, longest stay, summary places and peer.
func (p *page) joinForm(read map[string]string) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Join a call",
		Intro: []string{"The bot joins under its name and transcribes the call from its captions. When it is admitted it " +
			"introduces itself in the call's chat, unless that is off in the settings. Tell the people in the call either way."},
		Fields: []cards.Field{
			{ID: "url", Label: "Address", Required: true, Help: "The full Google Meet call address."},
			{ID: "mode", Label: "Mode", Kind: cards.FieldChoice, Value: read[meetconfig.Mode], Choices: []cards.Choice{
				{Value: meetconfig.Transcribe, Label: "Listen", Meaning: "Transcribes with its microphone off"},
				{Value: meetconfig.Speak, Label: "Listen and speak", Meaning: "Also speaks on request, in the profile's voice"}}},
			{ID: "duration", Label: "Duration limit", Value: spelled(read[meetconfig.Duration]), Help: "A number with s, m or h."},
			{ID: "deliver", Label: "Summary to", Value: read[meetconfig.Deliver], More: true, Help: "Destinations in scheduled-job syntax."},
			{ID: "node", Label: "Peer", More: true, Help: "A peer name from /peers to run the bot on, or auto."},
		},
		Submit: "Join",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			// The field starts at the setting's length, so a cleared field asks for an unlimited stay.
			request := &googlemeetv1.JoinRequest{Profile: p.profile, Url: strings.TrimSpace(values["url"]), Mode: values["mode"],
				Duration: cmp.Or(strings.TrimSpace(values["duration"]), "none"), Deliver: strings.TrimSpace(values["deliver"]),
				Node: strings.TrimSpace(values["node"])}
			p.hub.Busy("Asking the bot to join...")
			return send(p.hub, f, func() (*googlemeetv1.CallResponse, error) {
				return p.service.Join(p.kit.Env.Ctx, request)
			}, func(joined *googlemeetv1.CallResponse) tea.Cmd {
				// The page follows the call where it runs, the peer a join on auto picked too
				p.node = joined.GetNode()
				said := "The bot joins " + joined.GetCall().GetUrl() + "."
				if p.node != "" {
					said = "The bot joins " + joined.GetCall().GetUrl() + " on " + p.node + "."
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

// spelled writes a stored length of time as 1h30m, and 0 as empty.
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

// Sends what a form asked, the form busy until the answer came: what the answer does, or the failure said along the bottom
func send[R any](hub *cards.Hub, form *cards.Form, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	form.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return hub.Fail(tui.Reason(err))
			}
			return then(result)
		}
	})
}

// Asks what the bot is to say in its call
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

// Has the bot leave its call, asking first
func (p *page) leave(card *cards.Page) tea.Cmd {
	if !p.live() {
		return p.hub.Fail("The bot is in no call.")
	}
	card.Confirm(cards.Question{Text: "Have the bot leave " + p.call().GetUrl() + "?", Verb: "Leave"}, func() tea.Cmd {
		p.hub.Busy("Leaving...")
		request := &googlemeetv1.NodeRequest{Profile: p.profile, Node: p.status.GetNode()}
		return tui.Call(p.hub, func() (*googlemeetv1.CallResponse, error) {
			return p.service.Leave(p.kit.Env.Ctx, request)
		}, func(left *googlemeetv1.CallResponse) tea.Cmd {
			said := "The bot leaves the call within a few seconds."
			// A call nothing ran yet is called off at once, as /meet leave says of it
			if left.GetCall().GetState() == "left" {
				said = "The bot is no longer running in that call, so the call was ended."
			}
			return tea.Batch(p.hub.Done(said), p.load())
		})
	})
	return nil
}

// Shows all that was said in the call
func (p *page) transcript() tea.Cmd {
	call := p.call()
	if call == nil {
		return p.hub.Fail("The bot has not been in a call yet.")
	}
	request := &googlemeetv1.TranscriptRequest{Profile: p.profile, Node: p.status.GetNode(), Id: call.GetId()}
	return tui.Call(p.hub, func() (*googlemeetv1.TranscriptResponse, error) {
		return p.service.Transcript(p.kit.Env.Ctx, request)
	}, func(read *googlemeetv1.TranscriptResponse) tea.Cmd {
		lines := read.GetLines()
		if len(lines) == 0 {
			lines = []string{"Nothing was written down in the call yet."}
		}
		return p.hub.Push(p.text("Transcript of "+call.GetUrl(), lines))
	})
}

// Lists the calls kept where the call the page follows runs, each that ended with why, as /meet calls lists them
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
				state := stateOf(call)
				if call.GetState() == "left" && call.GetReason() != "" {
					state += ": " + words.Reason(call.GetReason())
				}
				blocks = append(blocks, append([]string{render.Heading(call.GetUrl(), t)}, render.Facts([]render.Fact{
					{Label: "Asked", Value: timeOf(call.GetAsked()).Local().Format("2006-01-02 15:04")}, {Label: "State", Value: state},
					{Label: "Transcribed", Value: strs.Count(int(call.GetLines()), "line")},
					{Label: "Summary", Value: call.GetSummarySaid()}}, w, t)...))
			}
			return render.Blocks(blocks...)
		}}))
	})
}

// Opens the bot's own browser to sign in to Google
func (p *page) signin() tea.Cmd {
	p.hub.Busy("Opening a browser...")
	return tui.Call(p.hub, func() (*googlemeetv1.SignInResponse, error) {
		return p.service.SignIn(p.kit.Env.Ctx, &googlemeetv1.ProfileRequest{Profile: p.profile})
	}, func(signing *googlemeetv1.SignInResponse) tea.Cmd {
		if p.status != nil {
			p.status.Standing = signing.GetStanding()
		}
		return p.hub.Done(signing.GetSaid())
	})
}

// Closes the browser signed in with and says whether it holds a Google sign-in
func (p *page) signed() tea.Cmd {
	p.hub.Busy("Looking at the sign-in...")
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

// Forgets the bot's Google sign-in, asking first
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

// Opens the settings of Google Meet for the profile of the page
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, meetconfig.Key)))
}
