package meet

import (
	"context"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the bot of a profile stands on this computer
type Standing struct {
	// The bot's own browser holds a Google sign-in, as the last sign-in found it, and when
	Signed   bool
	SignedAt time.Time
	// guest or signed_in, as the settings say
	Identity string
	// A browser is open for a person to sign in
	Signing bool
	// This icebath can start a browser for the bot
	Launches bool
	// What keeps this computer from giving the bot a virtual microphone, empty when nothing does
	DeviceMissing string
	// Words for the person when nothing of this computer drives calls now, empty when something does
	Unserved string
	// This icebath drives the profile's call now
	Driving bool
	// Calls asked of peers that are followed for their summaries
	Followed []Followed
	// People in a chat app may have the bot join, speak and leave
	FromChats bool
	// Peers of the profile, which the bot may sit in calls on
	Peers []string
}

// Whether the profile ever had the bot join a call, or set its sign-in up
func Used(cfg *config.Config) bool {
	return fsx.IsDir(folder(cfg))
}

// How the bot of the profile stands on this computer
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
