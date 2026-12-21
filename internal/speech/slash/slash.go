package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
}

// Register adds /voice, /speech, /recognition, and /wake to registry. host is the speech host, and chat answers /voice sent from a
// chat app.
func Register(registry *slash.Registry, host *speech.Speech, chat ChatVoice) {
	registry.Register(&commands{speech: host, chat: chat})
}

func (c *commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		// /voice is off in a code editor, which has neither the voice input of an icebath client nor the chat a chat app's /voice acts
		// on, so it could only fail there.
		{
			Name:        "voice",
			Usage:       "[@profile] [on|off|tts|toggle|status|join|leave]",
			Help:        "Manage voice input, spoken replies, or chat voice rooms",
			Run:         c.voice,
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
			Usage:       "[@profile] [on | off | toggle | status | provider <engine|auto> | phrase <text>]",
			Help:        "Turn wake-word listening on or off, or configure the engine and phrase",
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

func (c *commands) voice(ctx context.Context, call *slash.Call) (string, error) {
	if !surface.IsLocal(call.Platform) {
		return c.voiceChat(ctx, call)
	}
	cfg, named, action, err := c.resolveConfig(ctx, call)
	if err != nil {
		return "", err
	}
	word := strings.ToLower(action)
	switch word {
	case "":
		call.Open(slash.OpenView("voice").WithArgument(strings.TrimSpace(call.Argument)))
		return c.voiceSummary(ctx, cfg), nil
	case "status", "show":
		return c.voiceSummary(ctx, cfg), nil
	case "on", "enable":
		return c.setVoiceInput(ctx, cfg, call, named, true)
	case "off", "disable":
		return c.setVoiceInput(ctx, cfg, call, named, false)
	case "toggle":
		return c.setVoiceInput(ctx, cfg, call, named, !cfg.GetBool(speechconfig.Input))
	case "tts":
		return c.toggleSpeak(cfg, call, named)
	}
	call.Open(slash.OpenView("voice").WithArgument(strings.TrimSpace(call.Argument)))
	return "Usage: /voice [@profile] [on|off|tts|toggle|status]. " + c.voiceSummary(ctx, cfg), nil
}

// voiceChat hands /voice from a chat app to the gateway, which answers in the chat itself.
func (c *commands) voiceChat(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.chat.Voice(ctx, call.Config, call.SessionID, call.Argument)
}

func (c *commands) setVoiceInput(ctx context.Context, cfg *config.Config, call *slash.Call, named string, on bool) (string, error) {
	if on {
		rec := c.speech.Reading(cfg).Recognition(ctx)
		if rec.Hindrance != nil {
			call.Open(slash.OpenView("voice").WithArgument(profileArg(named, "recognition")))
			return "Voice input is not ready yet: " + strs.Full(rec.Hindrance.Cause), nil
		}
	}
	if err := cfg.Change(speechconfig.Input, on); err != nil {
		return "", fmt.Errorf("Could not update voice input: %s", strs.Full(err.Error()))
	}
	if on {
		return "Voice input is on.", nil
	}
	return "Voice input is off.", nil
}

func (c *commands) toggleSpeak(cfg *config.Config, call *slash.Call, named string) (string, error) {
	speak := !cfg.GetBool(speechconfig.SpeakReplies)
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

func (c *commands) voiceSummary(ctx context.Context, cfg *config.Config) string {
	input := onOff(cfg.GetBool(speechconfig.Input))
	speak := onOff(cfg.GetBool(speechconfig.SpeakReplies))
	wake := onOff(cfg.GetBool(speechconfig.WakeEnabled))
	return fmt.Sprintf("Voice input: %s. Spoken replies: %s (%s). Recognition: %s. Wake word: %s.",
		input, speak, c.speechStatus(cfg), c.recognitionStatus(ctx, cfg), wake)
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
		next, ok := display.Flag(verb, cfg.GetBool(speechconfig.WakeEnabled))
		if !ok {
			return "", errors.New("Usage: /wake [@profile] [on|off|toggle|status|provider <engine|auto>|phrase <text>].")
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
	}
	return "", errors.New("Usage: /wake [@profile] [on|off|toggle|status|provider <engine|auto>|phrase <text>].")
}

func wakeSummary(cfg *config.Config) string {
	enabled := onOff(cfg.GetBool(speechconfig.WakeEnabled))
	provider := cmp.Or(speech.Normal(cfg.GetString(speechconfig.WakeProvider)), speechconfig.AutoWake)
	phrase := speech.WakePhrase(cfg)
	return fmt.Sprintf("Wake word is %s (engine %s, phrase %q).", enabled, provider, phrase)
}

func (c *commands) wakeValues(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) == 1 && (strings.EqualFold(ask.Words[0], "provider") || strings.EqualFold(ask.Words[0], "engine")) {
		out := []slash.Value{{Text: speechconfig.AutoWake, About: "Choose the first ready wake word engine automatically"}}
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
