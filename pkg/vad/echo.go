package vad

import (
	"strings"
	"sync"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
)

// Speaker echo filtering.
const (
	// Similarity is the ratio at which a transcript counts as the speaker's own echo
	Similarity = 0.6
	// Fragment is the shortest transcript, in runes, matched against every stretch of longer spoken text
	Fragment = 10
	// EchoKeep is the number of runes of spoken text an Echoes keeps
	EchoKeep = 3000
)

// echoForm lowercases text and joins its words with single spaces.
func echoForm(text string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(text, unicode.IsSpace), " "))
}

// Echo reports whether transcript resembles spoken closely enough to be the speaker's own voice heard by the microphone. A similarity
// of 0 or less uses Similarity.
func Echo(transcript, spoken string, similarity float64) bool {
	if similarity <= 0 {
		similarity = Similarity
	}
	a, b := []rune(echoForm(transcript)), []rune(echoForm(spoken))
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if diff.Ratio(string(a), string(b)) >= similarity {
		return true
	}
	if len(a) < Fragment || len(a) >= len(b) {
		return false
	}
	for start := 0; start+len(a) <= len(b); start++ {
		if diff.Ratio(string(a), string(b[start:start+len(a)])) >= similarity {
			return true
		}
	}
	return false
}

// Echoes keeps the newest text spoken aloud, for the echo check of what the microphone hears next. It is safe for concurrent use.
type Echoes struct {
	mu     sync.Mutex
	keep   int
	spoken []rune
}

// NewEchoes returns an empty buffer that keeps keep runes, EchoKeep when keep is 0 or less.
func NewEchoes(keep int) *Echoes {
	if keep <= 0 {
		keep = EchoKeep
	}
	return &Echoes{keep: keep}
}

// Note adds text spoken aloud, followed by a space, dropping the oldest runes past the limit.
func (e *Echoes) Note(text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spoken = append(e.spoken, []rune(text+" ")...)
	if extra := len(e.spoken) - e.keep; extra > 0 {
		e.spoken = append([]rune(nil), e.spoken[extra:]...)
	}
}

// Text returns the spoken text kept.
func (e *Echoes) Text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return string(e.spoken)
}

// Reset drops the spoken text.
func (e *Echoes) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spoken = nil
}

// Echo reports whether transcript is the echo of the spoken text kept.
func (e *Echoes) Echo(transcript string, similarity float64) bool {
	return Echo(transcript, e.Text(), similarity)
}
