package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// pauseMark records when reconnection attempts for a failed chat app were paused, and why.
type pauseMark struct {
	at  time.Time
	why string
}

// pausedSince reports whether reconnection attempts for key are paused for link's current failure. A pause covers the failure it was
// set on; a link that failed again after a reconnect or a settings change is retried normally and the stale pause is dropped.
func (g *Gateway) pausedSince(key linkKey, link *Link) bool {
	link.mu.Lock()
	since, state := link.since, link.state
	link.mu.Unlock()
	g.controls.mu.Lock()
	defer g.controls.mu.Unlock()
	mark, ok := g.controls.paused[key]
	switch {
	case !ok:
		return false
	case state == Failed && !since.After(mark.at):
		return true
	case state == Failed:
		delete(g.controls.paused, key)
	}
	return false
}

// Paused reports whether reconnection attempts for profile's connection to app are paused, with the reason given when they were.
func (g *Gateway) Paused(profile, app string) (bool, string) {
	key := linkKey{profile, app}
	link, ok := g.linked(profile, app)
	if !ok || link.parent != nil || !g.pausedSince(key, link) {
		return false, ""
	}
	g.controls.mu.Lock()
	defer g.controls.mu.Unlock()
	return true, g.controls.paused[key].why
}

// PauseApp pauses or resumes reconnection attempts for profile's failed connection to app without changing its settings, returning a
// status sentence. Only a connection waiting to retry after a failure can be paused; resuming retries it at once.
func (g *Gateway) PauseApp(profile, app, by string, pause bool) (string, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, app)
	if !ok {
		return "", fmt.Errorf("No chat app named %s exists. Send /platforms to list them.", app)
	}
	key := linkKey{cfg.Profile(), platform.Name}
	link, held := g.linked(cfg.Profile(), platform.Name)
	failed := false
	if held && link.parent == nil {
		link.mu.Lock()
		failed = link.state == Failed
		link.mu.Unlock()
	}
	paused := held && link.parent == nil && g.pausedSince(key, link)
	switch {
	case pause && paused:
		return platform.Title + " reconnection attempts are already paused. Send /platforms resume " + platform.Name + " to retry.", nil
	case pause && !failed:
		return "", fmt.Errorf("%s is not waiting to reconnect after a failure, so there is nothing to pause.", platform.Title)
	case pause:
		why := "paused by " + cmp.Or(strings.TrimSpace(by), "someone")
		g.controls.mu.Lock()
		if g.controls.paused == nil {
			g.controls.paused = map[linkKey]pauseMark{}
		}
		g.controls.paused[key] = pauseMark{at: time.Now(), why: why}
		g.controls.mu.Unlock()
		// A paused connection lets its account go, so another profile may connect it meanwhile (recovery.go).
		link.letGo()
		g.platformsMoved(cfg.Profile())
		link.Log().Info().Str("by", by).Msg("Paused chat app reconnection attempts")
		return "Paused reconnection attempts for " + platform.Title + ". Send /platforms resume " + platform.Name + " to try again.", nil
	case !paused && failed && link.parked():
		// A link that gave its account up to another program reconnects only when asked (recovery.go).
		if err := g.Reconnect(cfg.Profile(), platform.Name); err != nil {
			return "", err
		}
		return "Reconnecting " + platform.Title + " now.", nil
	case !paused && failed:
		return platform.Title + " is already retrying its connection.", nil
	case !paused:
		return "", fmt.Errorf("%s reconnection attempts are not paused.", platform.Title)
	}
	g.controls.mu.Lock()
	delete(g.controls.paused, key)
	g.controls.mu.Unlock()
	if err := g.Reconnect(cfg.Profile(), platform.Name); err != nil {
		return "", err
	}
	return "Resumed " + platform.Title + "; reconnecting now.", nil
}

// PlatformsSaid lists cfg's chat apps for /platforms: which are connected, which are retrying after a failure and how often they tried,
// and which have their reconnection paused. With addresses it also lists the webhook address each one's console must call, which may
// hold a secret path token, so it is given only to a person at an icebath client and never to a chat sender.
func (g *Gateway) PlatformsSaid(cfg *config.Config, addresses bool) string {
	var connected, hooks, waiting []string
	statuses := g.Statuses(cfg.Profile())
	slices.SortFunc(statuses, func(a, b Status) int { return strings.Compare(a.Platform.Name, b.Platform.Name) })
	for _, status := range statuses {
		if !status.Wanted {
			continue
		}
		name := status.Platform.Name
		switch status.State {
		case Connected:
			connected = append(connected, name)
			if addresses && status.Webhook != "" {
				hooks = append(hooks, "- "+name+": "+status.Webhook)
			}
		case Failed:
			if paused, why := g.Paused(cfg.Profile(), name); paused {
				waiting = append(waiting, fmt.Sprintf("- %s: paused (%s). %s", name, why, strs.Full(status.Problem)))
				continue
			}
			line := fmt.Sprintf("- %s: retrying after %s", name, strs.Count(status.Tries, "failed attempt"))
			if !status.Next.IsZero() {
				line += ", next try in " + strs.About(max(time.Until(status.Next), time.Second))
			}
			if status.Attention {
				// The outage outlasted the reconnect alert time, or the link gave the account up to another program (recovery.go).
				line += ", needs attention (failing since " + status.Failing.Local().Format(time.DateTime) + ")"
			}
			waiting = append(waiting, line+". "+strs.Full(status.Problem))
		case Connecting:
			waiting = append(waiting, "- "+name+": connecting.")
		case "":
			if !status.Here {
				waiting = append(waiting, "- "+name+": managed by another icebath process.")
			}
		}
	}
	var b strings.Builder
	b.WriteString("Chat apps\n")
	if len(connected) == 0 {
		b.WriteString("Connected: none\n")
	} else {
		b.WriteString("Connected: " + strings.Join(connected, ", ") + "\n")
	}
	if len(hooks) > 0 {
		b.WriteString("Webhook addresses to enter in each app's console:\n" + strings.Join(hooks, "\n") + "\n")
	}
	if len(waiting) == 0 {
		b.WriteString("No chat app is waiting to reconnect.")
		return b.String()
	}
	b.WriteString(strings.Join(waiting, "\n"))
	b.WriteString("\n\nSend /platforms pause <app> to stop retrying a failed app, or /platforms resume <app> to retry it now.")
	return b.String()
}
