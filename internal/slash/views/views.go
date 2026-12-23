// Package views builds the slash command that opens the view of a feature. Every such command behaves the same way, so a feature
// states only its name, its usage, its help and where its facts come from.
package views

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// Said gives the text a view command answers with: the feature's own account of what its view shows for cfg's profile. rest is what
// the command was given after an "@profile" prefix.
type Said func(ctx context.Context, cfg *config.Config, call *slash.Call, rest string) (string, error)

// Of returns the command named name that opens the view of the same name and answers with what said returns. An "@profile" prefix of
// the argument names the profile the answer is about, when the connection may reach it. The whole argument goes to the client's view.
func Of(name, usage, help string, said Said) slash.Command {
	return slash.View(name, usage, help, func(ctx context.Context, call *slash.Call) (string, error) {
		cfg, rest := call.Config, strings.TrimSpace(call.Argument)
		if named, after := profile.Split(call.Argument); named != "" {
			reached, err := Profile(ctx, cfg, named)
			if err != nil {
				return "", err
			}
			cfg, rest = reached, strings.TrimSpace(after)
		}
		return said(ctx, cfg, call, rest)
	})
}

// Profile returns the configuration of the profile an "@profile" prefix names, the way an RPC resolves a profile it is asked about:
// the connection has to reach the profile, and the profile has to exist under a valid name. A mistyped name therefore reads and
// writes nothing, never creates the folder of a profile that does not exist, and a name such as "../x" never leads out of the
// profiles folder.
func Profile(ctx context.Context, cfg *config.Config, named string) (*config.Config, error) {
	if !server.Reaches(ctx, named) {
		return nil, errors.New("This connection cannot access profile " + named + ".")
	}
	return server.Profile(ctx, cfg, named)
}

// Status returns the view command named name that answers with what the feature's own status registrants report, and with nothing
// when they report nothing for the profile.
func Status(name, usage, help, nothing string, told ...status.Registrant) slash.Command {
	return Of(name, usage, help, Told(nothing, told...))
}

// Told returns a Said that answers with what the status registrants report, and with nothing when they report nothing.
func Told(nothing string, told ...status.Registrant) Said {
	return func(ctx context.Context, cfg *config.Config, _ *slash.Call, _ string) (string, error) {
		if said := status.Said(ctx, cfg, told...); said != "" {
			return said, nil
		}
		return nothing, nil
	}
}
