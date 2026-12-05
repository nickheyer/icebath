package speech

import (
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
)

// Stop phrases of a profile, lower case with blanks dropped
func StopPhrases(cfg *config.Config) []string {
	var phrases []string
	for _, phrase := range cfg.GetStringSlice(speechconfig.StopPhrases) {
		if phrase = strings.ToLower(strings.TrimSpace(phrase)); phrase != "" {
			phrases = append(phrases, phrase)
		}
	}
	return phrases
}

// Whether the whole utterance, its punctuation trimmed, is one of the stop phrases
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

// How alike a capture must be to what was spoken for it to count as the speaker's own sound
const echoSimilarity = 0.6

// Shortest capture compared piece by piece with what was spoken
const echoFragment = 10

func echoForm(text string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(text, unicode.IsSpace), " "))
}

// Whether a transcript reads as the speaker's own sound picked up again: alike with what was spoken as a whole, or with a stretch of it
func Echo(transcript, spoken string) bool {
	a, b := []rune(echoForm(transcript)), []rune(echoForm(spoken))
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if diff.Ratio(string(a), string(b)) >= echoSimilarity {
		return true
	}
	if len(a) < echoFragment || len(a) >= len(b) {
		return false
	}
	for start := 0; start+len(a) <= len(b); start++ {
		if diff.Ratio(string(a), string(b[start:start+len(a)])) >= echoSimilarity {
			return true
		}
	}
	return false
}

// Thresholds that a reply's own segment scores are read against: a segment whose no-speech chance is above silentChance and whose mean log
// probability is below doubtfulLogprob is silence the model wrote words for.
const (
	silentChance    = 0.6
	doubtfulLogprob = -1.0
)

// Scored returns the transcript of a reply that states its segments with their own scores, the segments the scores mark as silence left
// out. filtered is true when every segment was silence. scored is false when the reply states no segment scores, and then the reply's
// text is used as it is.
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
