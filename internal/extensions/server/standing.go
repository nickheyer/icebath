package server

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// surfaceKey tags a slash command's context with the client surface it came from.
type surfaceKey struct{}

// limitedKey tags a slash command's context when its sender runs under a list of allowed commands.
type limitedKey struct{}

// FromSurface tags ctx with the client surface a slash command came from ("tui", a chat app name,
// etc.) and whether the sender is restricted to an allowed-commands list.
func FromSurface(ctx context.Context, surface string, limited bool) context.Context {
	ctx = context.WithValue(ctx, surfaceKey{}, strings.ToLower(strings.TrimSpace(surface)))
	return context.WithValue(ctx, limitedKey{}, limited)
}

// terminalSurface reports whether the command came from a local terminal where browser sign-in
// can reach the loopback redirect, rather than a chat app or scheduled run.
func terminalSurface(ctx context.Context) bool {
	surface, tagged := ctx.Value(surfaceKey{}).(string)
	return !tagged || surface == "" || surface == "tui" || surface == "cli"
}

// changing returns the mutating subcommand phrase (such as "install" or "pack remove") for a
// /extensions call, or "" for read-only and disable operations.
func changing(verb string, words []strs.Word) string {
	sub := ""
	if len(words) > 0 {
		sub = strings.ToLower(words[0].Text)
	}
	switch verb {
	case "install", "update", "on", "remove", "restart", "signin", "signout", "refresh":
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
			"Run it from a local icebath window instead.")
	}
	return nil
}
