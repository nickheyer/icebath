package speech

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// StopPhrases returns configured stop phrases in lowercase with empty entries removed.
func StopPhrases(cfg *config.Config) []string {
	var phrases []string
	for _, phrase := range cfg.GetStringSlice(speechconfig.StopPhrases) {
		if phrase = strings.ToLower(strings.TrimSpace(phrase)); phrase != "" {
			phrases = append(phrases, phrase)
		}
	}
	return phrases
}

// StopPhrase reports whether transcript (ignoring surrounding punctuation and case) matches any stop phrase.
func StopPhrase(phrases []string, transcript string) bool {
	cleaned := strings.Trim(strings.ToLower(strings.TrimSpace(transcript)), ".,!?;: \t\n\"'")
	if cleaned == "" {
		return false
	}
	for _, phrase := range phrases {
		if phrase == cleaned {
			return true
		}
	}
	return false
}

// Segment confidence thresholds used to filter out hallucinated silence transcripts.
const (
	silentChance    = 0.6
	doubtfulLogprob = -1.0
)

// Scored filters segments from a verbose_json reply that fail no_speech_prob and avg_logprob thresholds.
// Returns filtered=true if all scored segments were silence, or scored=false if no segment scores are present.
func Scored(reply any) (text string, filtered, scored bool) {
	object, _ := reply.(map[string]any)
	segments, _ := object["segments"].([]any)
	var kept []string
	for _, raw := range segments {
		segment, _ := raw.(map[string]any)
		chance, hasChance := segment["no_speech_prob"].(float64)
		logprob, hasLogprob := segment["avg_logprob"].(float64)
		if !hasChance || !hasLogprob {
			continue
		}
		scored = true
		if chance > silentChance && logprob < doubtfulLogprob {
			continue
		}
		if said, _ := segment["text"].(string); strings.TrimSpace(said) != "" {
			kept = append(kept, strings.TrimSpace(said))
		}
	}
	if !scored {
		return "", false, false
	}
	return strings.Join(kept, " "), len(kept) == 0, true
}
