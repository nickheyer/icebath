package server

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// surfaceKey tags a slash command's context with the client surface it came from.
type surfaceKey struct{}

// limitedKey tags a slash command's context when its sender runs under a list of allowed commands.
type limitedKey struct{}

// callKey tags a slash command's context with the call it came in, which a verb asks for work only the caller's client does.
type callKey struct{}

// Calling tags ctx with the slash call a command came in, so a sign-in asks that call to open its link in the caller's client
// (slash.Call.OpenLink).
func Calling(ctx context.Context, call *slash.Call) context.Context {
	return context.WithValue(ctx, callKey{}, call)
}

// FromSurface tags ctx with the surface a slash command came from (a surface of icebath's own clients or the name of a chat app) and
// whether the sender is restricted to an allowed-commands list.
func FromSurface(ctx context.Context, surface string, limited bool) context.Context {
	ctx = context.WithValue(ctx, surfaceKey{}, strings.ToLower(strings.TrimSpace(surface)))
	return context.WithValue(ctx, limitedKey{}, limited)
}

// localSurface reports whether the command came from a local icebath surface rather than a chat app or unattended run.
func localSurface(ctx context.Context) bool {
	surface, _ := ctx.Value(surfaceKey{}).(string)
	return tools.Local(surface)
}

// changing returns the mutating subcommand phrase (such as "install" or "pack remove") for a /extensions call, or "" for read-only and
// disable operations. Bare install, add and update only list the catalog or the updates, and add installs as install does.
func changing(verb string, words []strs.Word) string {
	sub := ""
	if len(words) > 0 {
		sub = strings.ToLower(words[0].Text)
	}
	switch verb {
	case "install", "add", "update":
		if len(words) == 0 {
			return ""
		}
		if verb == "add" {
			return "install"
		}
		return verb
	case "on", "remove", "restart", "signin", "signout", "refresh":
		return verb
	case "pack", "packs":
		switch sub {
		case "install", "remove", "export":
			return "pack " + sub
		}
	case "project", "projects":
		switch sub {
		case "allow", "on", "set":
			return "project " + sub
		}
	case "doctor":
		for _, word := range words {
			switch strings.ToLower(strings.TrimLeft(word.Text, "-")) {
			case "fix", "repair":
				return "doctor fix"
			}
		}
	case "idle":
		if len(words) > 1 && strings.EqualFold(words[1].Text, "resume") {
			return "idle resume"
		}
	}
	return ""
}

// held blocks mutating /extensions commands unless invoked directly by the local user.
// Extensions register commands, hooks, and apps that run with the user's authority, so remote
// chat senders, restricted callers, scheduled jobs, and guarded contexts are rejected.
func held(ctx context.Context, what string) error {
	if why := tools.GuardOf(ctx); why != "" {
		return errors.New("/extensions " + what + " modifies what runs in this profile, so it was not run. " + why)
	}
	surface, _ := ctx.Value(surfaceKey{}).(string)
	limited, _ := ctx.Value(limitedKey{}).(bool)
	if limited || !tools.Local(surface) || tools.AuthorOf(ctx) != (tools.Author{}) {
		return errors.New("/extensions " + what + " modifies what runs in this profile and can only run locally in icebath. " +
			"Run it from an icebath client on this computer instead.")
	}
	return nil
}
