package terminal

import (
	"fmt"

	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Pending names the background command of profile whose end starts a turn later, empty when none: one still running that reports its
// completion or watches its output for patterns, or a finished one whose completion notice is queued and not delivered yet. A restart
// and a suspend wait for it, so the agent hears how the command ended.
func (t *Terminal) Pending(profile string) string {
	r := t.Jobs
	r.mu.Lock()
	running := make([]*Job, 0, len(r.running))
	for _, j := range r.running {
		if j.Config != nil && j.Config.Profile() == profile {
			running = append(running, j)
		}
	}
	r.mu.Unlock()
	for _, j := range running {
		if mode(j) == terminalconfig.NotifyOff {
			continue
		}
		j.mu.Lock()
		reports := !j.exited && (j.notify || len(j.patterns) > 0 && !j.watchOff)
		j.mu.Unlock()
		if reports {
			return fmt.Sprintf("the background command %s of the profile %s reports back when it ends", j.ID, profile)
		}
	}
	r.notes.mu.Lock()
	defer r.notes.mu.Unlock()
	for _, waiting := range r.notes.pending {
		for _, j := range waiting.completions {
			if j.Config != nil && j.Config.Profile() == profile {
				return fmt.Sprintf("the completion notice of the background command %s of the profile %s waits to be delivered", j.ID, profile)
			}
		}
	}
	return ""
}

// Backgrounds names a background command of profile still running, empty when none. A suspended machine would freeze it mid-run, so a
// suspend and an idle exit wait for it.
func (t *Terminal) Backgrounds(profile string) string {
	r := t.Jobs
	r.mu.Lock()
	running := make([]*Job, 0, len(r.running))
	for _, j := range r.running {
		if j.Config != nil && j.Config.Profile() == profile {
			running = append(running, j)
		}
	}
	r.mu.Unlock()
	for _, j := range running {
		if !j.Exited() {
			return fmt.Sprintf("the background command %s of the profile %s is still running", j.ID, profile)
		}
	}
	return ""
}
