package meet

import (
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Standing summarizes a profile's Google Meet bot readiness and state.
type Standing struct {
	// Cached Google sign-in status and verification timestamp.
	Signed   bool
	SignedAt time.Time
	// Configured identity mode: guest or signed_in.
	Identity string
	// True while an interactive sign-in browser window is open.
	Signing bool
	// True if browser launching is available.
	Launches bool
	// Reason virtual microphone routing is unavailable, or empty if ready.
	DeviceMissing string
	// Notice if no local service is running calls, or empty if served.
	Unserved string
	// True if this process is actively driving a call for the profile.
	Driving bool
	// Peer calls currently tracked for summary delivery.
	Followed []Followed
	// True if chat apps are permitted to control the bot.
	FromChats bool
	// Configured peer names for the profile.
	Peers []string
}

// Used reports whether the profile has any Google Meet state directory.
func Used(cfg *config.Config) bool {
	return fsx.IsDir(folder(cfg))
}

// Standing returns the current Google Meet bot readiness for cfg.
func (m *Meet) Standing(ctx context.Context, cfg *config.Config) Standing {
	out := Standing{Identity: cfg.GetString(meetconfig.Identity), Launches: m.browser.Launches(), DeviceMissing: DeviceMissing(ctx),
		Unserved: m.unserved(), Followed: m.Following(cfg), FromChats: cfg.GetBool(meetconfig.FromChats)}
	out.Signed, out.SignedAt = Signed(cfg)
	m.mu.Lock()
	_, out.Signing = m.signins[cfg.Profile()]
	_, out.Driving = m.bots[cfg.Profile()]
	m.mu.Unlock()
	if m.peers != nil {
		if list, err := m.peers.List(cfg); err == nil {
			for _, peer := range list {
				out.Peers = append(out.Peers, peer.Name)
			}
			slices.Sort(out.Peers)
		}
	}
	return out
}
