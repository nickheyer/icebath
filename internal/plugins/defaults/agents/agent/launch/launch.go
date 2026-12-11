package launch

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
)

// Turn completion words: Stopped is what a stopped reply's TurnStopped event says when something other than icebath's own stop
// stopped it, and Failed starts a failed reply's notice.
const (
	Stopped = "The reply was stopped."
	Failed  = "✗ "
)

// Busy-input notices emitted by the server and matched by the terminal app.
const (
	Queued     = "Your message is queued. It is sent when the current reply finishes."
	Stopping   = "Stopping the current reply. Your message is sent next."
	Steered    = "The agent reads your message at its next step: "
	Redirected = "Redirected the reply with your correction."
)

// Asked stores global launch flags and tracks touched sessions for shutdown finalization.
type Asked struct {
	mu    sync.Mutex
	given launch.Given
	held  []heldSession
}

// heldSession identifies a touched session and its profile.
type heldSession struct {
	id, profile string
}

// Hold records a session ID and profile touched during this launch.
func (a *Asked) Hold(id, profile string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !slices.ContainsFunc(a.held, func(h heldSession) bool { return h.id == id }) {
		a.held = append(a.held, heldSession{id: id, profile: profile})
	}
}

// finalize runs session-end hooks for all held sessions grouped by profile.
func (a *Asked) finalize(ctx context.Context, conn *connect.Client) {
	a.mu.Lock()
	held := a.held
	a.held = nil
	a.mu.Unlock()
	// Group session IDs by profile in first-seen order.
	var profiles []string
	ids := map[string][]string{}
	for _, h := range held {
		if _, ok := ids[h.profile]; !ok {
			profiles = append(profiles, h.profile)
		}
		ids[h.profile] = append(ids[h.profile], h.id)
	}
	agents := agentv1connect.NewAgentServiceClient(conn)
	for _, profile := range profiles {
		response, err := agents.Finalize(context.WithoutCancel(ctx), &agentv1.FinalizeRequest{SessionIds: ids[profile], Reason: "shutdown",
			Profile: profile})
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("Could not run session-end hooks for launched sessions")
			continue
		}
		// Standard output is the answer a script reads, so what the end hooks say goes to standard error.
		for _, message := range response.GetMessages() {
			fmt.Fprintln(os.Stderr, message)
		}
	}
}

// CloseReason is the end reason a terminal gives for a session of another icebath it was viewing when it closes.
const CloseReason = "cli_close"

// leave tells the server that owns the held sessions that this terminal is done with them. The server ends each one that no other
// client watches and that has nothing running or waiting, and leaves the rest open.
func (a *Asked) leave(ctx context.Context, conn *connect.Client) {
	a.mu.Lock()
	held := a.held
	a.held = nil
	a.mu.Unlock()
	agents := agentv1connect.NewAgentServiceClient(conn)
	// The server waits a moment for this terminal's own streams to close before it decides, so the sessions are left together.
	var wg sync.WaitGroup
	for _, h := range held {
		wg.Go(func() {
			if _, err := agents.Leave(context.WithoutCancel(ctx), &agentv1.LeaveRequest{SessionId: h.id, Profile: h.profile,
				Reason: CloseReason}); err != nil {
				log.Debug().Str("session", h.id).Err(err).Msg("Could not tell the server this terminal is done with the session")
			}
		})
	}
	wg.Wait()
}

type flags struct {
	asked *Asked
}

// Register adds global agent launch flags and returns the session tracker.
func Register(registry *launch.Registry) *Asked {
	asked := &Asked{}
	registry.Register(flags{asked: asked})
	return asked
}

func (flags) Flags() []launch.Flag {
	return []launch.Flag{
		{Names: []string{"--pass-session-id"}, Help: "Put the session id in the agent's system prompt"},
		{Names: []string{"--ignore-user-config"}, Help: "Use the default settings instead of the settings file, keys file still read"},
		{Names: []string{"--ignore-rules"}, Help: "Leave out rule files such as AGENTS.md, memory and preloaded skills"},
		{Names: []string{"--safe-mode"}, Help: "Leave out every customization, to find out whether your setup causes a problem"},
		{Names: []string{"-s", "--skills"}, Value: "names", Help: "Skills to load at the start, repeatable or separated by commas"},
	}
}

func (f flags) Around(ctx context.Context, conn *connect.Client, given launch.Given, run launch.Run) error {
	f.asked.mu.Lock()
	f.asked.given = given
	f.asked.mu.Unlock()
	if given.Has("--safe-mode") {
		// Disable customizations (including in-process MCP servers) in safe mode.
		os.Setenv("ICEBATH_SAFE_MODE", "1")
		os.Setenv("ICEBATH_IGNORE_RULES", "1")
	}
	err := run(ctx)
	// A terminal attached to another icebath only views that server's sessions: it tells that server it is done with them, and the
	// server ends the ones nobody else is in. Only the server that stops with this launch has its sessions finalized here.
	if cli.OwnServer(ctx) {
		f.asked.finalize(ctx, conn)
	} else {
		f.asked.leave(ctx, conn)
	}
	return err
}

// Launch converts launch flags and environment overrides into a Launch proto, or nil if none apply.
func (a *Asked) Launch() *agentv1.Launch {
	a.mu.Lock()
	given := a.given
	a.mu.Unlock()
	l := &agentv1.Launch{Skills: given.Values("-s")}
	asked := len(l.Skills) > 0
	for _, flag := range []struct {
		on  bool
		set **bool
	}{
		{given.Has("--pass-session-id"), &l.PassSessionId},
		{given.Has("--ignore-rules"), &l.IgnoreRules},
		{given.Has("--ignore-user-config") || config.Yes(os.Getenv("ICEBATH_IGNORE_USER_CONFIG")), &l.IgnoreUserConfig},
		{given.Has("--safe-mode") || config.Yes(os.Getenv("ICEBATH_SAFE_MODE")), &l.SafeMode},
		// Per-launch checkpoint override.
		{given.Has("--checkpoints"), &l.Checkpoints},
	} {
		if flag.on {
			*flag.set, asked = new(true), true
		}
	}
	if !asked {
		return nil
	}
	return l
}
