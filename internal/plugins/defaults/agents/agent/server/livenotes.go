package server

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A note about a plugin that went live while a session runs, kept by the plugin's key so a newer note replaces it
type liveNote struct {
	key  string
	text string
}

// queueLive queues a note announced for the open sessions of the profile on every run of the profile here, for the run's next tool result
// or message: it takes the place of the note of the same key still waiting there and goes last, and an empty note withdraws that note. It
// returns at once, as the announcer calls it on its own path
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

// takeLive gives every note waiting for the session, the oldest first and each apart from the next by a blank line, with every value
// held for the profile masked, and clears them so each is delivered once. Empty while none waits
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
