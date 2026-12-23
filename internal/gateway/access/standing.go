package access

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Standing records the surface a slash command originated from and what privileged controls
// (chat access, security audit, background services, emergency stop) the caller may invoke.
type Standing struct {
	// Source is the normalized lowercase client surface name.
	Source string
	// Local reports whether the local user invoked the command directly in icebath.
	Local bool
	// Approver reports whether a configured approver for Source sent the command from a direct chat.
	Approver bool
	// Guard holds the refusal reason when the caller cannot lower protections, or "" if permitted.
	Guard string
}

// Standing evaluates the caller's authority in ctx from the command's originator rather than the
// last surface to touch the session. A command without an explicit author (tools.AuthorOf) on a
// local surface counts as local. A command carrying an author (such as a scheduled job or loop
// started by a chat user) is never local and only qualifies as an approver when that author is
// an approver on platform in a direct chat.
func (a *Access) Standing(ctx context.Context, cfg *config.Config, platform string, peer *sessionsv1.Peer) Standing {
	return StandingOf(ctx, cfg, platform, peer)
}

// StandingOf evaluates the caller's standing as Access.Standing does, for a command that holds no Access engine: whether a sender is an
// approver is read from the profile's settings alone.
func StandingOf(ctx context.Context, cfg *config.Config, platform string, peer *sessionsv1.Peer) Standing {
	by := tools.AuthorOf(ctx)
	standing := Standing{Source: strings.ToLower(strings.TrimSpace(platform)), Guard: tools.GuardOf(ctx)}
	direct := peer.GetChatType() == Direct
	approver := func(user string) bool { return policy{cfg: cfg, app: normal(standing.Source)}.approver(known(user)) }
	switch {
	case by != (tools.Author{}):
		standing.Approver = !Local(standing.Source) && direct && by.ID != "" && approver(by.ID)
	case Local(standing.Source):
		standing.Local = true
	default:
		standing.Approver = direct && approver(peer.GetUserId())
	}
	return standing
}

// Lowers returns an error refusing command what (which performs changes) if s.Guard forbids
// lowering protections, or nil when allowed. Read-only and tightening commands skip this check.
func (s Standing) Lowers(what, changes string) error {
	if s.Guard == "" {
		return nil
	}
	return errors.New(what + " " + changes + ", so it was not run. " + s.Guard)
}
