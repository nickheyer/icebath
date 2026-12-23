package speech

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// KindLive is a full-duplex live voice model that hears and speaks in one session.
const KindLive = "live"

// livePlace is the slash command that shows the live voice settings, named in live voice errors.
const livePlace = "/settings " + speechconfig.Live

// LivePersona is the persona a live voice model follows. It stays short because live voice models have small context windows: the agent
// behind it carries the real instructions, tools, and memory.
const LivePersona = "You are icebath, a calm and friendly voice assistant. Speak naturally at an unhurried pace. " +
	"Be clear and direct, not overly cheerful. If the user is frustrated, acknowledge it briefly and focus on the next helpful step.\n\n" +
	"Backchannel policy: Use moderate backchannels. Acknowledge naturally without competing with the main response.\n\n" +
	"Interruption policy: Stop speaking when the user interrupts. Listen to what they say.\n\n" +
	"Delegation policy:\n" +
	"Backend tools:\n" +
	"- icebath agent: a full AI agent with tools. It can run commands, read and edit files, browse the web, search, remember things " +
	"across sessions, schedule tasks, and reason carefully about anything. It is the one who actually does work and knows facts.\n\n" +
	"Delegate to the backend when:\n" +
	"- The user asks a question that needs facts, current information, or careful reasoning.\n" +
	"- The user asks you to do, check, find, make, fix, run or remember anything.\n" +
	"- A correction changes work already requested.\n\n" +
	"Do not delegate to the backend when:\n" +
	"- The user greets you, makes small talk, or asks you to repeat a result already provided.\n" +
	"- You need a brief clarification to understand the request.\n\n" +
	"Delegate before giving an answer that depends on backend work. Do not guess the result while waiting; say briefly that you are " +
	"checking, then wait for the result."

// liveNote is the note prepended to the model input of a message that arrives from a live voice session.
const liveNote = "[Note: this message is a delegation from a live spoken conversation. The text is a voice transcript (it may contain " +
	"mis-hearings, hesitations and later corrections; use the latest intent). Your reply will be spoken aloud by a voice model that " +
	"paraphrases it: answer in plain conversational sentences, keep it short (a few sentences unless the user asked for detail), no " +
	"markdown, no lists, no code blocks, no URLs read out character by character. Do the work with your tools as usual; only the final " +
	"facts need to be spoken. Do not claim an action succeeded before it actually did.]"

// LiveSurface is the client surface of a message delegated from a live voice session.
const LiveSurface = "voice-live"

// LiveTurnNote returns the note prepended to the model input of a message delegated from a live voice session, followed by the recent
// spoken exchange the client sent with it, since the user's last words alone are often only "yes" or "Thursday, not Friday".
func LiveTurnNote(spoken string) string {
	spoken = strings.TrimSpace(spoken)
	if spoken == "" {
		return liveNote
	}
	return liveNote + "\n[Recent spoken conversation, newest last:\n" + spoken + "]"
}

// Talker describes a live voice service: one full-duplex voice model that holds the client's microphone and speaker and hands each real
// request to the agent, whose reply it speaks.
type Talker struct {
	// Service ID used in voice.live.service.
	Name  string
	Title string
	About string
	// Missing returns why a session cannot open with current settings, or empty when ready (must not install anything).
	Missing func(ctx context.Context, job *Job) string
	// Model and Voice return the configured model and voice, or empty when the service picks.
	Model, Voice func(job *Job) string
	// Open exchanges the client's WebRTC offer for the service's answer; the service credential never leaves the server.
	Open func(ctx context.Context, job *Job, offer Offer) (Answer, error)
	// Setup defines required keys and sign-in.
	Setup Setup
	// Choices lists the settings whose values SpeechService.Values lists, such as the voice or the model.
	Choices []Choices
}

// Offer is a client's request to open a live voice session.
type Offer struct {
	// SDP is the client's WebRTC offer, byte-exact.
	SDP string
	// Instructions is the persona the live voice model follows.
	Instructions string
	// History holds earlier text turns that seed the session, oldest first.
	History []Said
}

// Said is one text turn of an earlier exchange.
type Said struct {
	// Role is "user" or "assistant".
	Role string
	Text string
}

// Answer is the live voice service's reply to an Offer.
type Answer struct {
	// Session is the session ID at the service.
	Session string
	// SDP is the service's WebRTC answer.
	SDP   string
	Model string
}

// Talkers is implemented by registrants that offer live voice services.
type Talkers interface {
	Talkers(cfg *config.Config) []Talker
}

func (s Services) Talkers(*config.Config) []Talker { return s.Talking }

// Talkers returns registered live voice services for cfg with first-registered precedence.
func (r *Registry) Talkers(cfg *config.Config) []Talker {
	var out []Talker
	for _, registrant := range r.all() {
		offers, ok := registrant.(Talkers)
		if !ok {
			continue
		}
		for _, talker := range offers.Talkers(cfg) {
			if !slices.ContainsFunc(out, func(known Talker) bool { return known.Name == talker.Name }) {
				out = append(out, talker)
			}
		}
	}
	return out
}

// Talker returns the registered live voice service named name.
func (r *Registry) Talker(cfg *config.Config, name string) (Talker, bool) {
	name = Normal(name)
	for _, talker := range r.Talkers(cfg) {
		if talker.Name == name {
			return talker, true
		}
	}
	return Talker{}, false
}

// talkerOptions returns config options for registered live voice services.
func (s *Speech) talkerOptions(values *config.Config) []config.Option {
	var options []config.Option
	for _, talker := range s.Talkers(values) {
		options = append(options, config.Option{Value: talker.Name, Title: talker.Title, About: talker.About})
	}
	return options
}

// Talk is the profile's voice chat mode and live voice readiness.
type Talk struct {
	// Mode is speechconfig.ChainedChat or speechconfig.LiveChat.
	Mode string
	// Name is the configured or resolved live voice service.
	Name   string
	Talker Talker
	// Standing is the readiness of the resolved service.
	Standing Standing
	// Hindrance blocks live voice, or nil when a session can open.
	Hindrance *Hindrance
}

// Talking resolves the voice chat mode and the live voice service: the configured one, or the first ready one under Automatic.
func (j *Job) Talking(ctx context.Context) Talk {
	talk := Talk{Mode: speechconfig.ChainedChat}
	if Chosen(j.Config, speechconfig.ChatMode) == speechconfig.LiveChat {
		talk.Mode = speechconfig.LiveChat
	}
	talkers := j.Speech.Talkers(j.Config)
	chosen := Chosen(j.Config, speechconfig.LiveService)
	if chosen != "" && chosen != speechconfig.AutoLive {
		at := slices.IndexFunc(talkers, func(t Talker) bool { return t.Name == chosen })
		if at < 0 {
			talk.Name, talk.Standing = chosen, Standing{State: CantRun}
			talk.Hindrance = &Hindrance{Cause: "no live voice service is named " + chosen, Lack: LacksService, Service: chosen}
			return talk
		}
		talk.Name, talk.Talker, talk.Standing = chosen, talkers[at], j.TalkerStanding(ctx, talkers[at])
		talk.Hindrance = talk.Standing.Hindrance
		return talk
	}
	for _, talker := range talkers {
		if standing := j.TalkerStanding(ctx, talker); standing.Hindrance == nil {
			talk.Name, talk.Talker, talk.Standing = talker.Name, talker, standing
			return talk
		}
	}
	if len(talkers) > 0 {
		talk.Name, talk.Talker, talk.Standing = talkers[0].Name, talkers[0], j.TalkerStanding(ctx, talkers[0])
		talk.Hindrance = talk.Standing.Hindrance
		return talk
	}
	talk.Hindrance = &Hindrance{Cause: "no live voice service is available", Lack: LacksService}
	return talk
}

// TalkerStanding evaluates whether live voice service t can open a session.
func (j *Job) TalkerStanding(ctx context.Context, t Talker) Standing {
	return j.standing(offer{name: t.Name, title: t.Title, setup: t.Setup, missing: func() string {
		if t.Missing == nil {
			return ""
		}
		return t.Missing(ctx, j)
	}})
}

// Model returns the configured model of the resolved live voice service, or empty when the service picks.
func (t Talk) Model(job *Job) string {
	if t.Talker.Model == nil {
		return ""
	}
	return t.Talker.Model(job)
}

// Voice returns the configured voice of the resolved live voice service, or empty for the service default.
func (t Talk) Voice(job *Job) string {
	if t.Talker.Voice == nil {
		return ""
	}
	return t.Talker.Voice(job)
}

// Instructions returns the live voice persona followed by the profile's extra instructions.
func (j *Job) Instructions() string {
	if extra := j.Text(speechconfig.LiveInstructions, ""); extra != "" {
		return LivePersona + "\n\n" + extra
	}
	return LivePersona
}

// Converse opens a live voice session for the profile by exchanging the client's WebRTC offer at the live voice service. history seeds
// the session with earlier text turns.
func (j *Job) Converse(ctx context.Context, sdp string, history []Said) (Answer, Talk, error) {
	talk := j.Talking(ctx)
	if h := talk.Hindrance; h != nil {
		return Answer{}, talk, Misconfigured(strings.TrimSpace(h.Sentence() + " " + h.Remedy(livePlace)))
	}
	answer, err := talk.Talker.Open(ctx, j, Offer{SDP: sdp, Instructions: j.Instructions(), History: history})
	return answer, talk, err
}
