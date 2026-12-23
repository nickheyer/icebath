package server

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// liveNote is a queued plugin status note keyed by plugin so newer notes replace older ones.
type liveNote struct {
	key  string
	text string
}

// queueLive replaces or appends a live plugin note on all active runs for profile, or removes it if text is empty.
func (a *Agent) queueLive(profile, key, text string) {
	if key == "" {
		return
	}
	for _, r := range a.held() {
		r.mu.Lock()
		if r.profile == profile {
			r.live = slices.DeleteFunc(r.live, func(note liveNote) bool { return note.key == key })
			if text != "" {
				r.live = append(r.live, liveNote{key: key, text: text})
			}
		}
		r.mu.Unlock()
	}
}

// takeLive returns and clears all pending live notes for r, joined by blank lines and redacted for the profile.
func (r *run) takeLive() string {
	r.mu.Lock()
	notes, profile := r.live, r.profile
	r.live = nil
	r.mu.Unlock()
	texts := make([]string, 0, len(notes))
	for _, note := range notes {
		texts = append(texts, note.text)
	}
	return redact.Filled(profile, strings.Join(texts, "\n\n"))
}
