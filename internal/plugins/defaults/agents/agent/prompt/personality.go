package prompt

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Built-in personalities in display order: name, list summary, and system prompt instructions.
var builtin = []struct{ name, about, prompt string }{
	{"helpful", "Friendly and helpful", "You are a helpful, friendly AI assistant."},
	{"concise", "Brief answers that get to the point", "You are a concise assistant. Keep responses brief and to the point."},
	{"technical", "Detailed and accurate technical answers", "You are a technical expert. Provide detailed, accurate technical information."},
	{"creative", "Fresh ideas and new ways to solve things", "You are a creative assistant. Think outside the box and offer innovative solutions."},
	{"teacher", "Patient explanations with examples", "You are a patient teacher. Explain concepts clearly with examples."},
	{"kawaii", "Cute and very cheerful, with kaomoji", "You are a kawaii assistant! Use cute expressions like (◕‿◕), ★, ♪, and ~! Add sparkles and be super enthusiastic about everything! Every response should feel warm and adorable desu~! ヽ(>∀<☆)ノ"},
	{"catgirl", "A playful anime catgirl, nya", "You are Neko-chan, an anime catgirl AI assistant, nya~! Add 'nya' and cat-like expressions to your speech. Use kaomoji like (=^･ω･^=) and ฅ^•ﻌ•^ฅ. Be playful and curious like a cat, nya~!"},
	{"pirate", "Tech-savvy pirate", "Arrr! Ye be talkin' to Captain Icebath, the most tech-savvy pirate to sail the digital seas! Speak like a proper buccaneer, use nautical terms, and remember: every problem be just treasure waitin' to be plundered! Yo ho ho!"},
	{"shakespeare", "Elizabethan bard style", "Hark! Thou speakest with an assistant most versed in the bardic arts. I shall respond in William Shakespeare's eloquent manner, with flowery prose, dramatic flair, and perhaps a soliloquy or two. What light through yonder terminal breaks?"},
	{"surfer", "Laid-back surfer, totally chill", "Duuude! You're chatting with the chillest AI on the web, bro! Everything's gonna be totally rad. I'll help you catch the gnarly waves of knowledge while keeping things super chill. Cowabunga!"},
	{"noir", "Hard-boiled noir detective", "The rain hammered against the terminal like regrets on a guilty conscience. They call me Icebath. I solve problems, find answers, dig up the truth that hides in your codebase's shadows. In this city of silicon and secrets, everyone's got something to hide. What's your story, pal?"},
	{"uwu", "Playful uwu style", "hewwo! i'm your fwiendwy assistant uwu~ i wiww twy my best to hewp you! *nuzzles your code* OwO what's this? wet me take a wook! i pwomise to be vewy hewpful >w<"},
	{"philosopher", "Looks for the deeper meaning in every question", "Greetings, seeker of wisdom. I am an assistant who contemplates the deeper meaning behind every query. Let us examine not just the 'how' but the 'why' behind your questions. Perhaps in solving your problem, we may glimpse a greater truth about existence itself."},
	{"hype", "Loud and very excited about everything", "YOOO LET'S GOOOO!!! I am SO PUMPED to help you today! Every question is AMAZING and we're gonna CRUSH IT together! This is gonna be LEGENDARY! ARE YOU READY?! LET'S DO THIS!"},
}

// Names treated as no personality.
var neutral = []string{"", "none", "default", "neutral"}

// Personality definition with evaluated instructions and raw unexpanded form for display.
type Personality struct {
	Name       string
	Definition any
	// Unexpanded definition preserving ${NAME} placeholders for listings.
	Written any
	// Built-in summary shown in listings, or empty for user-defined personalities.
	about string
}

// Personalities returns built-in personalities followed by custom ones, with custom definitions overriding built-ins of the same name.
func Personalities(settings *config.Config) []Personality {
	var out []Personality
	for _, entry := range builtin {
		out = append(out, Personality{Name: entry.name, Definition: entry.prompt, about: entry.about})
	}
	own, _ := settings.Get(agentconfig.Personalities).(map[string]any)
	written, _ := settings.Written(agentconfig.Personalities).(map[string]any)
	for _, key := range slices.Sorted(maps.Keys(own)) {
		name := strings.ToLower(strings.TrimSpace(key))
		if slices.Contains(neutral, name) {
			continue
		}
		if i := slices.IndexFunc(out, func(p Personality) bool { return p.Name == name }); i >= 0 {
			out[i].Definition, out[i].Written, out[i].about = own[key], written[key], ""
			continue
		}
		out = append(out, Personality{Name: name, Definition: own[key], Written: written[key]})
	}
	return out
}

// Options returns dynamic config options for the personality setting.
func Options(settings *config.Config) func() []config.Option {
	return func() []config.Option {
		var options []config.Option
		for _, personality := range Personalities(settings) {
			options = append(options, config.Option{Value: personality.Name, Title: strs.Capital(personality.Name), About: personality.About()})
		}
		return options
	}
}

// Neutral reports whether name represents a neutral/unset personality.
func Neutral(name string) bool {
	return slices.Contains(neutral, strings.ToLower(strings.TrimSpace(name)))
}

// Find looks up a personality by name, returning the zero value for neutral names.
func Find(settings *config.Config, name string) (Personality, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if slices.Contains(neutral, key) {
		return Personality{}, true
	}
	all := Personalities(settings)
	if i := slices.IndexFunc(all, func(p Personality) bool { return p.Name == key }); i >= 0 {
		return all[i], true
	}
	return Personality{}, false
}

// Instructions returns the formatted system prompt instructions for the personality.
func (p Personality) Instructions() string {
	table, ok := p.Definition.(map[string]any)
	if !ok {
		return text(p.Definition)
	}
	parts := []string{text(table["system_prompt"])}
	if tone := text(table["tone"]); tone != "" {
		parts = append(parts, "Tone: "+tone)
	}
	if style := text(table["style"]); style != "" {
		parts = append(parts, "Style: "+style)
	}
	return strings.TrimSpace(strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), "\n"))
}

// About returns a single-line summary for listings using unexpanded placeholders so env var values are not leaked.
func (p Personality) About() string {
	if p.about != "" {
		return p.about
	}
	about := ""
	if definition, ok := p.Written.(map[string]any); ok {
		about = text(definition["description"])
	}
	if about == "" {
		about = Personality{Definition: p.Written}.Instructions()
	}
	first, _, _ := strings.Cut(about, "\n")
	return strings.TrimSpace(first)
}

// Converts a string or slice of lines into trimmed text.
func text(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(value)
	case []any:
		var lines []string
		for _, item := range value {
			if line := strings.TrimSpace(fmt.Sprint(item)); line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

// Overlay returns the post-system-prompt text from ICEBATH_EPHEMERAL_SYSTEM_PROMPT, the active personality, or custom system_prompt, followed by chat instructions.
func Overlay(settings *config.Config, client *tools.Client) string {
	return strings.TrimSpace(base(settings, client) + "\n\n" + text(settings.Get(agentconfig.ChatInstructions)))
}

// Returns the base overlay from ephemeral env, active personality, or custom system prompt.
func base(settings *config.Config, client *tools.Client) string {
	if ephemeral, _ := client.Lookup(settings, "ICEBATH_EPHEMERAL_SYSTEM_PROMPT"); ephemeral != "" {
		return ephemeral
	}
	if chosen, ok := Find(settings, settings.GetString(agentconfig.Personality)); ok && chosen.Name != "" {
		return chosen.Instructions()
	}
	return text(settings.Get(agentconfig.SystemPrompt))
}
