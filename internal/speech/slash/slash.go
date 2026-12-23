package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ChatVoice handles /voice invocations for messaging chat sessions linked to the gateway.
type ChatVoice interface {
	Voice(ctx context.Context, cfg *config.Config, session, argument string) error
}

type commands struct {
	// speech checks that a service is ready before a command turns it on, and validates the service a command names.
	speech *speech.Speech
	// chat answers /voice in a chat app, where it manages voice replies and voice rooms.
	chat ChatVoice
	// voice runs voice mode on this computer's microphone and speakers, which /voice here starts and stops.
	voice *voice.Voice
}

// Register adds /voice, /speech, /recognition, and /wake to registry. host is the speech host, chat answers /voice sent from a chat
// app, and vo runs voice mode on this computer.
func Register(registry *slash.Registry, host *speech.Speech, chat ChatVoice, vo *voice.Voice) {
	registry.Register(&commands{speech: host, chat: chat, voice: vo})
}

// Usage lines of the commands, which their refusals repeat.
const (
	voiceUsage = "/voice [@profile] [on|off|tts|toggle|status|join|leave|here [on|off|status]|live [on|off|auto|<service>]]"
	wakeUsage  = "/wake [@profile] [on|off|toggle|status|provider <engine|auto>|phrase <text>|install [engine]|key <key>]"
)

func (c *commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		// /voice is off in a code editor, which neither reads replies aloud nor holds the chat a chat app's /voice acts on, so it could
		// only fail there.
		{
			Name:        "voice",
			Usage:       "[@profile] [on|off|tts|toggle|status|join|leave|here [on|off|status]|live [on|off|auto|<service>]]",
			Help:        "Manage spoken replies, voice mode on this computer, live voice or chat voice rooms",
			Run:         c.voiceCommand,
			Values:      c.voiceValues,
			Off:         []string{surface.ACP},
			Sessionless: true,
			UiAction:    slash.OpenView("voice"),
		},
		{
			Name:        "speech",
			Usage:       "[@profile] [status | auto | <service>]",
			Help:        "View or choose the text-to-speech service",
			Run:         c.tts,
			Values:      c.speechValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("voice").WithArgument("speech"),
		},
		{
			Name:        "recognition",
			Usage:       "[@profile] [status | on | off | auto | <service>]",
			Help:        "View or choose the speech-to-text recognition service",
			Run:         c.stt,
			Values:      c.recognitionValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("voice").WithArgument("recognition"),
		},
		{
			Name:        "wake",
			Usage:       "[@profile] [on | off | toggle | status | provider <engine|auto> | phrase <text> | install [engine] | key <key>]",
			Help:        "Turn wake-word listening on or off, configure the engine and phrase, or install the engine and set its key",
			Run:         c.wake,
			Values:      c.wakeValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("voice").WithArgument("wake"),
		},
	}
}

// resolveConfig returns the settings the call edits: those of the profile an "@profile" prefix names, or the caller's own. It also
// returns that profile's name and the argument left after the prefix.
func (c *commands) resolveConfig(ctx context.Context, call *slash.Call) (*config.Config, string, string, error) {
	named, rest := profile.Split(call.Argument)
	if named == "" {
		return call.Config, "", strings.TrimSpace(rest), nil
	}
	cfg, err := views.Profile(ctx, call.Config, named)
	if err != nil {
		return nil, "", "", err
	}
	return cfg, named, strings.TrimSpace(rest), nil
}

func (c *commands) voiceCommand(ctx context.Context, call *slash.Call) (string, error) {
	if !surface.IsLocal(call.Platform) {
		return c.voiceChat(ctx, call)
	}
	cfg, named, action, err := c.resolveConfig(ctx, call)
	if err != nil {
		return "", err
	}
	head, rest, _ := strings.Cut(action, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(head) {
	case "":
		call.Open(slash.OpenView("voice").WithArgument(strings.TrimSpace(call.Argument)))
		return c.voiceSummary(ctx, cfg), nil
	case "status", "show":
		return c.voiceSummary(ctx, cfg), nil
	case "on", "enable":
		return c.setSpeak(cfg, call, named, true)
	case "off", "disable":
		return c.setSpeak(cfg, call, named, false)
	case "toggle", "tts":
		return c.setSpeak(cfg, call, named, !cfg.GetBool(speechconfig.SpeakReplies))
	case "here":
		return c.here(ctx, cfg, rest)
	case "live":
		return c.live(cfg, rest)
	}
	call.Open(slash.OpenView("voice").WithArgument(strings.TrimSpace(call.Argument)))
	return "Usage: " + voiceUsage + ". " + c.voiceSummary(ctx, cfg), nil
}

// voiceChat hands /voice from a chat app to the gateway, which answers in the chat itself.
func (c *commands) voiceChat(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.chat.Voice(ctx, call.Config, call.SessionID, call.Argument)
}

// setSpeak turns spoken replies on or off, and does not turn them on while no voice is ready.
func (c *commands) setSpeak(cfg *config.Config, call *slash.Call, named string, speak bool) (string, error) {
	if speak {
		spk := c.speech.Reading(cfg).Speaking()
		if spk.Hindrance != nil {
			call.Open(slash.OpenView("voice").WithArgument(profileArg(named, "speaking")))
			return "Spoken replies are not ready yet: " + strs.Full(spk.Hindrance.Cause), nil
		}
	}
	if err := cfg.Change(speechconfig.SpeakReplies, speak); err != nil {
		return "", fmt.Errorf("Could not update spoken replies: %s", strs.Full(err.Error()))
	}
	if speak {
		return "Replies are now read aloud.", nil
	}
	return "Replies are no longer read aloud.", nil
}

// here starts, stops or reports voice mode on the microphone and speakers of the computer running icebath.
func (c *commands) here(ctx context.Context, cfg *config.Config, verb string) (string, error) {
	switch strings.ToLower(verb) {
	case "", "status", "show":
		return hereSummary(c.voice.Here(ctx, cfg)), nil
	case "on", "start":
		state, err := c.voice.StartHere(ctx, cfg, &speechv1.HereStartRequest{Profile: cfg.Profile(), Persist: true})
		if err != nil {
			return "", fmt.Errorf("Voice mode on this computer could not start: %s", strs.Full(voice.Clean(cfg.Profile(), err.Error())))
		}
		return "Voice mode on this computer is on and starts with the server. " + hereSummary(state), nil
	case "off", "stop":
		state, err := c.voice.StopHere(ctx, true)
		if err != nil {
			return "", fmt.Errorf("Voice mode on this computer could not stop: %s", strs.Full(err.Error()))
		}
		return "Voice mode on this computer is off. " + hereSummary(state), nil
	}
	return "", errors.New("Usage: /voice here [on|off|status].")
}

// hereSummary describes voice mode on this computer in a sentence or two.
func hereSummary(state *speechv1.HereState) string {
	if !state.GetRunning() {
		text := "Voice mode on this computer is not running."
		if hint := state.GetHint(); hint != "" {
			text += " " + strs.Full(hint)
		}
		return text
	}
	trigger := "after the wake phrase"
	switch state.GetTrigger() {
	case speechv1.Trigger_TRIGGER_OPEN:
		trigger = "all the time"
	case speechv1.Trigger_TRIGGER_PUSH:
		trigger = "when a client says to"
	}
	if state.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER && state.GetPhrase() != "" {
		trigger = fmt.Sprintf("after %q", state.GetPhrase())
	}
	text := fmt.Sprintf("Voice mode on this computer listens %s on %s and speaks on %s, in profile %s.", trigger,
		cmp.Or(state.GetInput().GetName(), "the default microphone"), cmp.Or(state.GetOutput().GetName(), "the default speaker"),
		state.GetProfile())
	if hint := state.GetHint(); hint != "" {
		text += " " + strs.Full(hint)
	}
	return text
}

// live turns the live voice chat style on or off, or picks the live voice service.
func (c *commands) live(cfg *config.Config, arg string) (string, error) {
	switch word := strings.ToLower(arg); word {
	case "":
		mode := "step by step"
		if speech.Chosen(cfg, speechconfig.ChatMode) == speechconfig.LiveChat {
			mode = "live voice"
		}
		return "Voice chats run " + mode + ".", nil
	case "on", "off":
		mode := speechconfig.ChainedChat
		if word == "on" {
			mode = speechconfig.LiveChat
		}
		if err := cfg.Change(speechconfig.ChatMode, mode); err != nil {
			return "", fmt.Errorf("Could not update the voice chat style: %s", strs.Full(err.Error()))
		}
		if word == "on" {
			return "Voice chats in apps that offer live voice run with a live voice model.", nil
		}
		return "Voice chats run step by step: record, transcribe, reply, then speak.", nil
	}
	chosen, err := c.speech.ChooseTalker(cfg, arg)
	if err != nil {
		return "", fmt.Errorf("Could not select the live voice service: %s", strs.Full(err.Error()))
	}
	if chosen == "" || chosen == speechconfig.AutoLive {
		return "Live voice service set to Automatic.", nil
	}
	return "Live voice service set to " + chosen + ".", nil
}

func (c *commands) voiceSummary(ctx context.Context, cfg *config.Config) string {
	speak := onOff(cfg.GetBool(speechconfig.SpeakReplies))
	wake := onOff(cfg.GetBool(speechconfig.WakeEnabled))
	here := "off"
	if state := c.voice.Here(ctx, cfg); state.GetRunning() {
		here = "on"
	}
	return fmt.Sprintf("Spoken replies: %s (%s). Recognition: %s. Wake word: %s. Voice mode on this computer: %s.", speak, c.speechStatus(cfg),
		c.recognitionStatus(ctx, cfg), wake, here)
}

func (c *commands) voiceValues(_ context.Context, ask slash.Ask) []slash.Value {
	switch {
	case len(ask.Words) == 1 && strings.EqualFold(ask.Words[0], "here"):
		return []slash.Value{
			{Text: "on", About: "Start voice mode on this computer, also when the server starts"},
			{Text: "off", About: "Stop voice mode on this computer"},
			{Text: "status", About: "Show voice mode on this computer"},
		}
	case len(ask.Words) == 1 && strings.EqualFold(ask.Words[0], "live"):
		out := []slash.Value{
			{Text: "on", About: "Run voice chats with a live voice model"},
			{Text: "off", About: "Run voice chats step by step"},
			{Text: speechconfig.AutoLive, About: "Choose the first ready live voice service automatically"},
		}
		return append(out, configOptionValues(ask.Config, speechconfig.LiveService, speechconfig.AutoLive)...)
	case len(ask.Words) > 0:
		return nil
	}
	return []slash.Value{
		{Text: "on", About: "Read replies aloud"},
		{Text: "off", About: "Stop reading replies aloud"},
		{Text: "status", About: "Show voice status"},
		{Text: "here", About: "Voice mode on this computer's microphone and speakers"},
		{Text: "live", About: "Live voice chat style and service"},
	}
}

func (c *commands) tts(ctx context.Context, call *slash.Call) (string, error) {
	cfg, named, arg, err := c.resolveConfig(ctx, call)
	if err != nil {
		return "", err
	}
	switch word := strings.ToLower(arg); word {
	case "":
		call.Open(slash.OpenView("voice").WithArgument(profileArg(named, "speech")))
		return "Text to speech: " + c.speechStatus(cfg) + ".", nil
	case "status", "show":
		return "Text to speech: " + c.speechStatus(cfg) + ".", nil
	}
	chosen, err := c.speech.ChooseVoice(cfg, arg)
	if err != nil {
		return "", fmt.Errorf("Could not select text-to-speech service: %s", strs.Full(err.Error()))
	}
	if chosen == "" || chosen == speechconfig.AutoVoice {
		return "Text-to-speech service set to Automatic.", nil
	}
	return "Text-to-speech service set to " + chosen + ".", nil
}

func (c *commands) speechStatus(cfg *config.Config) string {
	spk := c.speech.Reading(cfg).Speaking()
	label := cmp.Or(spk.Voice.Title, spk.Name, speechconfig.AutoVoice)
	if spk.Hindrance != nil {
		return label + " (not ready: " + strings.TrimSuffix(spk.Hindrance.Cause, ".") + ")"
	}
	return label + " (ready)"
}

func (c *commands) speechValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) > 0 {
		return nil
	}
	out := []slash.Value{
		{Text: "status", About: "Show text-to-speech status"},
		{Text: speechconfig.AutoVoice, About: "Choose the first ready voice automatically"},
	}
	return append(out, configOptionValues(ask.Config, speechconfig.TTSProvider, speechconfig.AutoVoice)...)
}

func (c *commands) stt(ctx context.Context, call *slash.Call) (string, error) {
	cfg, named, arg, err := c.resolveConfig(ctx, call)
	if err != nil {
		return "", err
	}
	switch word := strings.ToLower(arg); word {
	case "":
		call.Open(slash.OpenView("voice").WithArgument(profileArg(named, "recognition")))
		return "Speech recognition: " + c.recognitionStatus(ctx, cfg) + ".", nil
	case "status", "show":
		return "Speech recognition: " + c.recognitionStatus(ctx, cfg) + ".", nil
	case "on", "enable":
		if err := cfg.Change(speechconfig.STTEnabled, true); err != nil {
			return "", fmt.Errorf("Could not enable speech recognition: %s", strs.Full(err.Error()))
		}
		return "Speech recognition is on.", nil
	case "off", "disable":
		if err := cfg.Change(speechconfig.STTEnabled, false); err != nil {
			return "", fmt.Errorf("Could not disable speech recognition: %s", strs.Full(err.Error()))
		}
		return "Speech recognition is off.", nil
	}
	chosen, err := c.speech.ChooseRecognizer(cfg, arg)
	if err != nil {
		return "", fmt.Errorf("Could not select speech recognition service: %s", strs.Full(err.Error()))
	}
	if chosen == "" || chosen == speechconfig.AutoRecognizer {
		return "Speech recognition service set to Automatic.", nil
	}
	return "Speech recognition service set to " + chosen + ".", nil
}

func (c *commands) recognitionStatus(ctx context.Context, cfg *config.Config) string {
	if !cfg.GetBool(speechconfig.STTEnabled) {
		return "off"
	}
	rec := c.speech.Reading(cfg).Recognition(ctx)
	label := cmp.Or(rec.Recognizer.Title, rec.Name, speechconfig.AutoRecognizer)
	if rec.Hindrance != nil {
		return label + " (not ready: " + strings.TrimSuffix(rec.Hindrance.Cause, ".") + ")"
	}
	return label + " (ready)"
}

func (c *commands) recognitionValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) > 0 {
		return nil
	}
	out := []slash.Value{
		{Text: "status", About: "Show speech recognition status"},
		{Text: "on", About: "Enable speech recognition"},
		{Text: "off", About: "Disable speech recognition"},
		{Text: speechconfig.AutoRecognizer, About: "Choose the first ready recognizer automatically"},
	}
	return append(out, configOptionValues(ask.Config, speechconfig.STTProvider, speechconfig.AutoRecognizer)...)
}

func (c *commands) wake(ctx context.Context, call *slash.Call) (string, error) {
	cfg, named, arg, err := c.resolveConfig(ctx, call)
	if err != nil {
		return "", err
	}
	head, rest, _ := strings.Cut(arg, " ")
	verb := strings.ToLower(strings.TrimSpace(head))
	rest = strings.TrimSpace(rest)
	switch verb {
	case "":
		call.Open(slash.OpenView("voice").WithArgument(profileArg(named, "wake")))
		return wakeSummary(cfg), nil
	case "status", "show":
		return wakeSummary(cfg), nil
	case "on", "off", "toggle":
		next, ok := strs.Toggle(verb, cfg.GetBool(speechconfig.WakeEnabled))
		if !ok {
			return "", errors.New("Usage: " + wakeUsage + ".")
		}
		if err := cfg.Change(speechconfig.WakeEnabled, next); err != nil {
			return "", fmt.Errorf("Could not update wake word: %s", strs.Full(err.Error()))
		}
		if next {
			return fmt.Sprintf("Wake word is on. Say %q to talk.", speech.WakePhrase(cfg)), nil
		}
		return "Wake word is off.", nil
	case "provider", "engine":
		if rest == "" {
			return "", errors.New("Usage: /wake provider <engine|auto>.")
		}
		provider, _, err := c.speech.SetWake(cfg, &rest, nil)
		if err != nil {
			return "", fmt.Errorf("Could not update wake word engine: %s", strs.Full(err.Error()))
		}
		return "Wake word engine set to " + provider + ".", nil
	case "phrase":
		if rest == "" {
			return "", errors.New("Usage: /wake phrase <text>.")
		}
		_, phrase, err := c.speech.SetWake(cfg, nil, &rest)
		if err != nil {
			return "", fmt.Errorf("Could not update wake phrase: %s", strs.Full(err.Error()))
		}
		return fmt.Sprintf("Wake phrase set to %q.", phrase), nil
	case "install":
		var said []string
		engine, err := voice.InstallEngine(ctx, c.speech, nil, cfg, rest, func(step string) {
			if step = strings.TrimSpace(step); step != "" {
				said = append(said, strs.Full(step))
			}
		})
		if err != nil {
			return "", fmt.Errorf("Could not install %s: %s", cmp.Or(engine.Title, "the wake word engine"),
				strs.Full(voice.Clean(cfg.Profile(), err.Error())))
		}
		return strings.Join(said, " "), nil
	case "key":
		engine, err := voice.SaveKey(c.speech, cfg, rest)
		if err != nil {
			return "", fmt.Errorf("Could not save the access key: %s", strs.Full(err.Error()))
		}
		return "The access key of " + engine.Title + " is saved in " + engine.KeyEnv + ".", nil
	}
	return "", errors.New("Usage: " + wakeUsage + ".")
}

func wakeSummary(cfg *config.Config) string {
	enabled := onOff(cfg.GetBool(speechconfig.WakeEnabled))
	provider := cmp.Or(speech.Normal(cfg.GetString(speechconfig.WakeProvider)), speechconfig.AutoWake)
	phrase := speech.WakePhrase(cfg)
	return fmt.Sprintf("Wake word is %s (engine %s, phrase %q).", enabled, provider, phrase)
}

func (c *commands) wakeValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) == 1 && (strings.EqualFold(ask.Words[0], "provider") || strings.EqualFold(ask.Words[0], "engine") ||
		strings.EqualFold(ask.Words[0], "install")) {
		out := []slash.Value{{Text: speechconfig.AutoWake, About: "The first ready wake word engine"}}
		return append(out, configOptionValues(ask.Config, speechconfig.WakeProvider, speechconfig.AutoWake)...)
	}
	if len(ask.Words) > 0 {
		return nil
	}
	return []slash.Value{
		{Text: "on", About: "Enable wake-word listening"},
		{Text: "off", About: "Disable wake-word listening"},
		{Text: "toggle", About: "Toggle wake-word listening"},
		{Text: "status", About: "Show wake-word status"},
		{Text: "provider", About: "Choose wake-word engine"},
		{Text: "phrase", About: "Set the wake phrase"},
		{Text: "install", About: "Install what the wake-word engine needs"},
		{Text: "key", About: "Set the access key of the wake-word engine"},
	}
}

func configOptionValues(cfg *config.Config, key, skip string) []slash.Value {
	if cfg == nil {
		return nil
	}
	_, setting, ok := cfg.Setting(key)
	if !ok {
		return nil
	}
	var options []config.Option
	switch {
	case setting.OptionsOf != nil:
		options = setting.OptionsOf(cfg)
	case setting.Options != nil:
		options = setting.Options()
	}
	var out []slash.Value
	for _, option := range options {
		if option.Value == "" || option.Value == skip {
			continue
		}
		out = append(out, slash.Value{Text: option.Value, About: cmp.Or(option.About, option.Title)})
	}
	return out
}

func profileArg(named, section string) string {
	if named == "" {
		return section
	}
	if section == "" {
		return "@" + named
	}
	return "@" + named + " " + section
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
