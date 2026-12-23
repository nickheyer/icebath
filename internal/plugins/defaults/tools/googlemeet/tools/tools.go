package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Tool names for Google Meet operations.
const (
	Join       = "meet_join"
	Status     = "meet_status"
	Transcript = "meet_transcript"
	Say        = "meet_say"
	Leave      = "meet_leave"
)

// Toolset identifier for Google Meet tools.
const toolset = "google_meet"

// Maximum transcript response size before spilling to a file.
const maxResult = 100000

type registrant struct {
	calls *meet.Meet
}

func Register(registry *tools.Registry, calls *meet.Meet) {
	registry.Register(registrant{calls: calls})
}

// Reports whether the bot can join calls locally or via a peer.
func (r registrant) ready(env *tools.Env) bool {
	return r.calls.Ready(env.Config)
}

func lacks(*tools.Env) string {
	return "Requires browser tools enabled locally or a configured peer that supports Google Meet calls."
}

func (r registrant) Tools() []tools.Def {
	// Shared property schema for targeting a local host or peer node.
	node := tools.Property("string", "Peer name from /peers to run the bot on, such as a host signed in to Google. "+
		"Use auto for the sole peer that can join calls. Defaults to the local host.")
	def := func(name, title, about, icon string, effect tools.Effect, schema map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Google Meet", Icon: icon, Schema: schema,
			Handler: handler, Returns: meetReturns(), Check: r.ready, Lacks: lacks, MaxResultChars: maxResult, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly}
	}
	join := def(Join, "Join a Meet call", "Join a Google Meet call and transcribe live captions", tools.IconRecord, tools.Mutates,
		tools.Schema("Join a Google Meet call and write live captions to a transcript with speakers and timestamps. Only "+
			"https://meet.google.com/ URLs are accepted, and the bot never joins calls automatically. Returns immediately while a browser "+
			"opens the call and requests entry: check progress with meet_status, read the transcript with meet_transcript, and disconnect with meet_leave. "+
			"Once admitted, the bot introduces itself in chat unless announcements are disabled (in that case inform participants yourself or via meet_say). "+
			"Generates and delivers a summary when the call ends.", []string{"url"}, map[string]any{
			"url": tools.Property("string", "Full call URL, such as https://meet.google.com/abc-defg-hij."),
			"mode": map[string]any{"type": "string", "enum": []string{"transcribe", "speak"}, "description": "transcribe listens only with " +
				"the microphone muted. speak also allows meet_say to speak in the profile's voice. Defaults to the configured mode."},
			"guest_name": tools.Property("string", "Bot display name when joining as a guest. Defaults to the configured name."),
			"duration":   tools.Property("string", "Maximum stay duration, such as 30m, 2h, or 90s. Use none for unlimited. Defaults to the configured duration."),
			"headed":     tools.Property("boolean", "Show the bot's browser window. Defaults to the configured setting."),
			"summary":    tools.Property("boolean", "Generate a summary after the call ends. Defaults to the configured setting."),
			"deliver": tools.Property("string", "Summary delivery destinations (such as "+
				"telegram:12345 or file:~/notes/meet.md). Defaults to this session."),
			"node": node,
		}), tools.Bind(r.join))
	join.Subject = "url"
	// Call transcripts contain untrusted external participant speech.
	read := def(Transcript, "Meet transcript", "Read the transcript from the bot's Google Meet call", tools.IconRead, tools.ReadOnly,
		tools.Schema("Transcript of the bot's current or most recent Google Meet call as [HH:MM:SS] Speaker: text lines. "+
			"Returns the full transcript unless last is specified.", nil, map[string]any{
			"last": map[string]any{"type": "integer", "minimum": 1, "description": "Return only the trailing N lines to follow a live call incrementally."},
			"id":   tools.Property("string", "Call ID from meet_status. Defaults to the current or most recent call."),
			"node": node,
		}), tools.Bind(r.transcript))
	read.Untrusted = true
	return []tools.Def{
		join,
		def(Status, "Meet call status", "Check the bot's current or last Google Meet call status", tools.IconFetch,
			tools.ReadOnly, tools.Schema("Status of the bot's current or most recent Google Meet call, including state (joining, "+
				"lobby, in_call, or left), termination reason, transcript line count, and last caption timestamp.", nil,
				map[string]any{"node": node}), tools.Bind(r.status)),
		read,
		def(Say, "Say in a Meet call", "Speak text aloud in the active Google Meet call", tools.IconOutput, tools.Mutates,
			tools.Schema("Speak text aloud in the active Google Meet call using the profile's voice. Requires speak mode. "+
				"Returns immediately. Speech queues after active playback and stops if a participant speaks over it.",
				[]string{"text"}, map[string]any{"text": tools.Property("string", "Text to speak aloud."), "node": node}), tools.Bind(r.say)),
		def(Leave, "Leave a Meet call", "Disconnect the bot from its active Google Meet call", tools.IconKill, tools.Mutates,
			tools.Schema("Disconnect the bot from its active Google Meet call, stop caption transcription, and finalize the transcript. "+
				"Returns success false if no call is active.", nil, map[string]any{"node": node}), tools.Bind(r.leave)),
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

// Formats a tool error payload, including the peer node if specified.
func failed(err error, node string) string {
	out := map[string]any{"success": false, "error": err.Error()}
	if node != "" {
		out["node"] = node
	}
	return tools.JSON(out)
}

// Parses a call duration string; empty uses the default and none/0 disables the limit.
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
		return 0, fmt.Errorf("%s is not a valid duration. Use a format such as 30m, 2h, or 90s.", text)
	}
	return length, nil
}

func (r registrant) join(ctx context.Context, call *tools.Call, args joinArgs) (string, error) {
	if strings.TrimSpace(args.URL) == "" {
		return failed(errors.New("Provide the call URL, such as https://meet.google.com/abc-defg-hij."), ""), nil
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

// Converts meet.Status to a tool JSON map.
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
		out["summary"] = "Generating summary."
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
	out["note"] = "The bot will leave the call within a few seconds."
	// Calls without an active runner are marked ended immediately.
	if told.Status.State == meet.Left {
		out["note"] = "The bot was no longer active in that call, so the call is marked as ended."
	}
	return tools.JSON(out), nil
}

// meetReturns is the shape every Google Meet tool's result shares: the call, its state and transcript, and what an action did.
func meetReturns() map[string]any {
	at := func(description string) map[string]any {
		return map[string]any{"type": "string", "format": "date-time", "description": description}
	}
	return tools.Returned("", []string{"success"}, map[string]any{
		"success":         tools.Property("boolean", "True when the action was done."),
		"error":           tools.Property("string", "Why it was not, or the last error of the call."),
		"id":              tools.Property("string", "ID of the call."),
		"url":             tools.Property("string", "Address of the call."),
		"mode":            tools.Property("string", "How the bot takes part: transcribe or speak."),
		"name":            tools.Property("string", "Name the bot joined under."),
		"state":           tools.Property("string", "State of the bot in the call, or none when it was never in one."),
		"in_call":         tools.Property("boolean", "True while the bot is in the call."),
		"in_lobby":        tools.Property("boolean", "True while the bot waits to be let in."),
		"captioning":      tools.Property("boolean", "True while captions are written down."),
		"announced":       tools.Property("boolean", "True when the bot introduced itself in the chat of the call."),
		"mic":             tools.Property("string", "State of the bot's microphone: off, on or unknown."),
		"live":            tools.Property("boolean", "True while the call goes on."),
		"total":           tools.Property("integer", "Transcript lines in all."),
		"lines":           map[string]any{"description": "Transcript lines written so far, or for meet_transcript the lines read."},
		"transcript":      tools.Property("string", "The transcript lines read, one a line."),
		"transcript_path": tools.SavedFile("File the call's transcript is written to."),
		"path":            tools.SavedFile("File the transcript was read from."),
		"summary":         map[string]any{"description": "Whether a summary is made when the call ends, or what became of the summary."},
		"duration":        tools.Property("string", "Longest the bot stays in the call."),
		"asked":           at("When the bot was asked to join."),
		"joined":          at("When the bot was let in."),
		"last_caption":    at("When the last caption was written down."),
		"ended":           at("When the call ended for the bot."),
		"last_spoke":      at("When the bot last spoke."),
		"talked_over":     at("When someone last spoke over the bot, which stops its speech."),
		"node":            tools.Property("string", "Peer the bot runs on."),
		"resumed":         tools.Property("integer", "How many times another process took the call up again."),
		"speak_ready":     tools.Property("boolean", "True when the bot can speak in the call."),
		"spoken":          tools.Property("integer", "How many times the bot spoke in the call."),
		"voice_route":     tools.Property("string", "How the bot's voice reaches the call."),
		"note":            tools.Property("string", "Words about the call or the action."),
		"reason":          tools.Property("string", "Why the call ended."),
	})
}

// SavedFolders names the folder of the profile the call transcripts are written in, which transcript_path and path name. It is the
// calls folder and not the whole Meet folder, which also holds the signed-in browser profile of the bot.
func (registrant) SavedFolders() []string { return []string{"meet/calls"} }
