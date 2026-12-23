package speech

import (
	"context"
	"strings"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Auxiliary model tasks registered by speech.
type tasks struct{}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{
		{Name: speechconfig.VoiceChat, Title: "Voice mode", About: "Model used for voice chat responses", Order: 100, Timeout: 120, Effort: "none"},
		{Name: speechconfig.AudioTags, Title: "Speech tags", About: "Model used to add tone tags to spoken text", Order: 110, Timeout: 30},
	}
}

// Shared prompt instructions for audio-tag rewriting.
const (
	tagRules = "Rules:\n- Preserve the spoken words, order, and meaning.\n- Do not add new spoken sentences or remove existing spoken words.\n"
	tagTail  = "- Do not explain or comment.\n- Return only the tagged TTS script."
)

// Tagged rewrites text using the speech tags auxiliary model, returning fallback on error or empty output.
func (j *Job) Tagged(ctx context.Context, system, prompt, fallback, label, instead string, level zerolog.Level) string {
	if j.Aux == nil {
		return fallback
	}
	temperature := 0.7
	text, err := j.Aux.Complete(ctx, auxiliary.Request{Task: speechconfig.AudioTags, Messages: auxiliary.Prompt(system, prompt), Temperature: &temperature})
	if err != nil {
		log.WithLevel(level).Ctx(ctx).Msg(label + " audio tag rewrite failed; using " + instead + ": " + err.Error())
		return fallback
	}
	if text = unfenced(text); text != "" {
		return text
	}
	return fallback
}

// TagRules wraps extra instructions with the standard tag-rewriting rules.
func TagRules(extra string) string {
	return tagRules + extra + tagTail
}

// unfenced strips an enclosing markdown code fence from text.
func unfenced(text string) string {
	text = strings.TrimSpace(text)
	if m, _ := fence().FindStringMatch(text); m != nil {
		return strings.TrimSpace(group(*m, 1))
	}
	return text
}

// fence matches text wrapped in a single markdown code fence and captures what is inside it.
var fence = pattern("(?s)^```(?:[A-Za-z0-9_-]+)?\\s*(.*?)\\s*```$")
