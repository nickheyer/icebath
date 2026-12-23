package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// viewing returns /storage and /search. told is the sessions host's own status, which a bare /storage ends with. Both run in every
// client and chat app, and a bare one also opens the client's view of the same name.
func (c commands) viewing(told status.Registrant) slash.Commands {
	return slash.Commands{
		{Name: "storage", Usage: "[@profile] " + sessionsserver.StorageUsage, Help: "Clean up, export, repair and import sessions",
			UiAction: slash.OpenView("storage"), Sessionless: true, ReadOnly: true,
			Run: c.profiled(func(ctx context.Context, cfg *config.Config, call *slash.Call, rest string) (string, error) {
				if rest == "" {
					return c.storage(ctx, cfg, call, told)
				}
				return c.verbs.Storage(ctx, asker(cfg, call), rest)
			})},
		{Name: "search", Usage: "[@profile] <words>", Help: "Search session messages", UiAction: slash.OpenView("search"),
			Sessionless: true, ReadOnly: true,
			Run: c.profiled(func(ctx context.Context, cfg *config.Config, call *slash.Call, rest string) (string, error) {
				return c.verbs.Search(ctx, asker(cfg, call), rest)
			})},
	}
}

// profiled returns a Run that reads an "@profile" prefix of the argument the way views.Of reads it, so the answer is about the profile
// it names when the connection may reach it, and hands said the rest of the argument.
func (c commands) profiled(said views.Said) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		cfg, rest := call.Config, strings.TrimSpace(call.Argument)
		if cfg == nil {
			cfg = c.config
		}
		if named, after := profile.Split(call.Argument); named != "" {
			reached, err := views.Profile(ctx, cfg, named)
			if err != nil {
				return "", err
			}
			cfg, rest = reached, strings.TrimSpace(after)
		}
		return said(ctx, cfg, call, rest)
	}
}

// asker says who runs a /storage or /search command: the profile it is about, the folder of the session it was typed in, and the
// surface it came from.
func asker(cfg *config.Config, call *slash.Call) sessionsserver.Asker {
	return sessionsserver.Asker{Config: cfg, Folder: call.Cwd, Platform: call.Caller().Surface}
}

// storage answers a bare /storage with the store's counts, size, place and health, then what the sessions host reports about itself.
func (c commands) storage(ctx context.Context, cfg *config.Config, call *slash.Call, told status.Registrant) (string, error) {
	said, err := c.verbs.Storage(ctx, asker(cfg, call), "stats")
	if err != nil {
		return "", fmt.Errorf("The session store could not be read. %s", strs.Full(err.Error()))
	}
	var out strings.Builder
	out.WriteString(said + "\n")
	if more := status.Said(ctx, cfg, told); more != "" {
		out.WriteString(more + "\n")
	}
	out.WriteString("/storage help lists what /storage does. /autoprune deletes old sessions at server startup.")
	return out.String(), nil
}
