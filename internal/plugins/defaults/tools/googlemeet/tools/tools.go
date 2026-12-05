package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Names of the tools, as alpha named them
const (
	Join       = "meet_join"
	Status     = "meet_status"
	Transcript = "meet_transcript"
	Say        = "meet_say"
	Leave      = "meet_leave"
)

// Toolset of the Google Meet tools
const toolset = "google_meet"

// Most of a transcript a call returns kept in the session before it is saved to a file
const maxResult = 100000

type registrant struct {
	calls *meet.Meet
}

func Register(registry *tools.Registry, calls *meet.Meet) {
	registry.Register(registrant{calls: calls})
}

// Whether the bot can sit in a call for the profile: here, with a browser this icebath starts, or on a peer
func (r registrant) ready(env *tools.Env) bool {
	return r.calls.Ready(env.Config)
}

func lacks(*tools.Env) string {
	return "It needs the browser tools turned on here, or one of the profile's peers that can join calls."
}

// Argument naming where the bot sits in the call
var node = tools.Property("string", "Peer name from /peers to run the bot on, such as a computer with a browser signed in to Google. "+
	"Use auto for the only peer that can join calls. Default: this computer.")

func (r registrant) Tools() []tools.Def {
	def := func(name, title, about, icon string, effect tools.Effect, schema map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Google Meet", Icon: icon, Schema: schema,
			Handler: handler, Check: r.ready, Lacks: lacks, MaxResultChars: maxResult, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly}
	}
	join := def(Join, "Join a Meet call", "Have the bot join a Google Meet call and transcribe it", tools.IconRecord, tools.Mutates,
		tools.Schema("Join a Google Meet call and write its live captions into a transcript with speakers and times. Only "+
			"https://meet.google.com/ addresses are accepted, and the bot never joins a call on its own. It returns immediately while a browser "+
			"opens the call and asks to join: follow it with meet_status, read the transcript with meet_transcript, end it with meet_leave. "+
			"When it is admitted, the bot introduces itself in the call's chat and says that it takes notes, unless that is off in the settings. In that case "+
			"tell the people in the call yourself, with meet_say when it speaks. A summary is written when the call ends and delivered to "+
			"this session unless the settings give another destination.", []string{"url"}, map[string]any{
			"url": tools.Property("string", "Full call address, such as https://meet.google.com/abc-defg-hij."),
			"mode": map[string]any{"type": "string", "enum": []string{"transcribe", "speak"}, "description": "transcribe only listens, with " +
				"the microphone off. speak also lets meet_say talk in the call in the profile's voice. Default: the setting."},
			"guest_name": tools.Property("string", "The bot's guest name. Default: the setting."),
			"duration":   tools.Property("string", "Time limit for the bot's stay, such as 30m, 2h or 90s. Use none for no limit. Default: the setting."),
			"headed":     tools.Property("boolean", "Show the bot's browser window. Default: the setting."),
			"summary":    tools.Property("boolean", "Make a summary once the call ends. The setting when left out."),
			"deliver": tools.Property("string", "Summary destinations in scheduled-job delivery syntax, such as "+
				"telegram:12345 or file:~/notes/meet.md. Default: this session."),
			"node": node,
		}), tools.Bind(r.join))
	join.Subject = "url"
	// What people said in a call is outside content, handed the model as data
	read := def(Transcript, "Meet transcript", "Read what was said in the bot's Google Meet call", tools.IconRead, tools.ReadOnly,
		tools.Schema("The transcript of the bot's current Google Meet call, otherwise its last call: one line each, [HH:MM:SS] Speaker: text. "+
			"The whole transcript unless last is set.", nil, map[string]any{
			"last": map[string]any{"type": "integer", "minimum": 1, "description": "Only the last lines, this many: for following a call " +
				"as it goes without reading it all again."},
			"id":   tools.Property("string", "Call id from meet_status. Default: the current or last call."),
			"node": node,
		}), tools.Bind(r.transcript))
	read.Untrusted = true
	return []tools.Def{
		join,
		def(Status, "Meet call status", "See whether the bot is in its call and how much it wrote down", tools.IconFetch,
			tools.ReadOnly, tools.Schema("Status for the bot's current Google Meet call, or its last call: whether it is joining, waiting in the "+
				"lobby, in the call or left and why, plus its transcript line count and last caption time.", nil,
				map[string]any{"node": node}), tools.Bind(r.status)),
		read,
		def(Say, "Say in a Meet call", "Have the bot say something aloud in its Google Meet call", tools.IconOutput, tools.Mutates,
			tools.Schema("Speak the text aloud in the bot's Google Meet call, in the profile's voice. The call must have been joined with "+
				"mode speak. It returns immediately. The bot speaks after its earlier speech finishes, and stops when a user talks over it.",
				[]string{"text"}, map[string]any{"text": tools.Property("string", "What to say."), "node": node}), tools.Bind(r.say)),
		def(Leave, "Leave a Meet call", "Have the bot leave its Google Meet call", tools.IconKill, tools.Mutates,
			tools.Schema("Leave the bot's Google Meet call, stop transcribing captions and close the transcript. When no call is joined it "+
				"returns success false.", nil, map[string]any{"node": node}), tools.Bind(r.leave)),
	}
}

type joinArgs struct {
	URL       string `json:"url"`
	Mode      string `json:"mode"`
	GuestName string `json:"guest_name"`
	Duration  string `json:"duration"`
	Headed    *bool  `json:"headed"`
	Summary   *bool  `json:"summary"`
	Deliver   string `json:"deliver"`
	Node      string `json:"node"`
}

// Failure of a call as the model reads it, with where the bot sits
func failed(err error, node string) string {
	out := map[string]any{"success": false, "error": err.Error()}
	if node != "" {
		out["node"] = node
	}
	return tools.JSON(out)
}

// Length a call lasts at most as the model typed it: zero for the setting, below zero for no limit
func lasting(text string) (time.Duration, error) {
	text = strings.ToLower(strings.TrimSpace(text))
	switch text {
	case "":
		return 0, nil
	case "0", "none", "no limit", "unlimited", "forever":
		return -1, nil
	}
	length, ok := runner.Interval(text)
	if !ok {
		return 0, fmt.Errorf("%s is not a duration. Give one such as 30m, 2h or 90s.", text)
	}
	return length, nil
}

func (r registrant) join(ctx context.Context, call *tools.Call, args joinArgs) (string, error) {
	if strings.TrimSpace(args.URL) == "" {
		return failed(errors.New("Give the call's address, such as https://meet.google.com/abc-defg-hij."), ""), nil
	}
	duration, err := lasting(args.Duration)
	if err != nil {
		return failed(err, ""), nil
	}
	told, err := r.calls.JoinAt(ctx, call.Env.Config, args.Node, meet.Invite{URL: args.URL, Mode: args.Mode, Name: args.GuestName,
		Duration: duration, Headed: args.Headed, Summary: args.Summary, Deliver: args.Deliver, Session: call.SessionID})
	if err != nil {
		return failed(err, args.Node), nil
	}
	out := map[string]any{"success": true, "id": told.Status.ID, "url": told.Status.URL, "mode": told.Status.Mode,
		"name": told.Status.Name, "state": told.Status.State, "summary": told.Status.Summary}
	if told.Status.Duration > 0 {
		out["duration"] = told.Status.Duration.String()
	}
	if told.Node != "" {
		out["node"] = told.Node
	} else {
		out["transcript_path"] = meet.TranscriptPath(call.Env.Config, told.Status.ID)
	}
	if told.Said != "" {
		out["note"] = told.Said
	}
	return tools.JSON(out), nil
}

type nodeArgs struct {
	Node string `json:"node"`
}

// How a call stands as the model reads it
func standing(st meet.Status, node string) map[string]any {
	out := map[string]any{"success": true, "id": st.ID, "url": st.URL, "mode": st.Mode, "name": st.Name, "state": st.State,
		"in_call": st.State == meet.InCall, "in_lobby": st.State == meet.Lobby, "lines": st.Lines, "captioning": st.Captioning,
		"announced": st.Announced}
	put := func(key string, at time.Time) {
		if !at.IsZero() {
			out[key] = at.Format(time.RFC3339)
		}
	}
	put("asked", st.Asked)
	put("joined", st.Joined)
	put("last_caption", st.LastCaption)
	put("ended", st.Ended)
	for key, value := range map[string]string{"reason": st.Reason, "error": st.Error, "mic": st.Mic, "voice_route": st.Route,
		"summary": st.SummarySaid} {
		if value != "" {
			out[key] = value
		}
	}
	if st.Mode == "speak" {
		out["speak_ready"], out["spoken"] = st.SpeakReady, st.Spoken
		put("last_spoke", st.LastSpoke)
		put("talked_over", st.BargedIn)
	}
	if st.Resumed > 0 {
		out["resumed"] = st.Resumed
	}
	if st.SummaryOwed {
		out["summary"] = "Being written."
	}
	if node != "" {
		out["node"] = node
	}
	return out
}

func (r registrant) status(ctx context.Context, call *tools.Call, args nodeArgs) (string, error) {
	told, err := r.calls.StatusAt(ctx, call.Env.Config, args.Node)
	if err != nil {
		return failed(err, args.Node), nil
	}
	if !told.Found {
		return tools.JSON(map[string]any{"success": false, "state": "none", "error": "The bot has not been in a call for this profile yet."}), nil
	}
	out := standing(told.Status, told.Node)
	if told.Said != "" {
		out["note"] = told.Said
	}
	return tools.JSON(out), nil
}

type transcriptArgs struct {
	Last int    `json:"last"`
	ID   string `json:"id"`
	Node string `json:"node"`
}

func (r registrant) transcript(ctx context.Context, call *tools.Call, args transcriptArgs) (string, error) {
	out, there, err := r.calls.TranscriptAt(ctx, call.Env.Config, args.Node, strings.TrimSpace(args.ID), max(args.Last, 0))
	if err != nil {
		return failed(err, args.Node), nil
	}
	result := map[string]any{"success": true, "id": out.ID, "live": out.Live, "total": out.Total, "lines": out.Lines,
		"transcript": strings.Join(out.Lines, "\n")}
	if there != "" {
		result["node"] = there
	} else {
		result["path"] = out.Path
	}
	return tools.JSON(result), nil
}

type sayArgs struct {
	Text string `json:"text"`
	Node string `json:"node"`
}

func (r registrant) say(ctx context.Context, call *tools.Call, args sayArgs) (string, error) {
	said, err := r.calls.SayAt(ctx, call.Env.Config, args.Node, args.Text)
	if err != nil {
		return failed(err, args.Node), nil
	}
	return tools.JSON(map[string]any{"success": true, "note": said}), nil
}

func (r registrant) leave(ctx context.Context, call *tools.Call, args nodeArgs) (string, error) {
	told, err := r.calls.LeaveAt(ctx, call.Env.Config, args.Node)
	if err != nil {
		return failed(err, args.Node), nil
	}
	out := standing(told.Status, told.Node)
	out["note"] = "The bot leaves the call within a few seconds."
	// A call nothing ran yet is called off at once, as /meet leave says of it
	if told.Status.State == meet.Left {
		out["note"] = "The bot is no longer running in that call, so the call was ended."
	}
	return tools.JSON(out), nil
}
