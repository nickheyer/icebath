package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// updateAll plans every available update and, when confirmed, applies the ones that need no review.
func (v *Verbs) updateAll(ctx context.Context, cfg *config.Config, apply bool) string {
	plan := v.service.host.UpdateAll(ctx, cfg, apply)
	var b strings.Builder
	if plan.Err != nil {
		b.WriteString(strs.Full(plan.Err.Error()) + "\n")
	}
	if len(plan.Movable) == 0 {
		for _, skip := range plan.Skipped {
			fmt.Fprintf(&b, "- skipped %s: %s\n", skip.Name, skip.Reason)
		}
		b.WriteString("No extension updates to apply.")
		return b.String()
	}
	if !apply {
		b.WriteString("**Extension updates available**\n")
		for i, move := range plan.Movable {
			fmt.Fprintf(&b, "%d. %s: %s -> %s (%s)\n", i+1, move.Name, shortened(move.From), shortened(move.To), move.Source)
		}
		for _, skip := range plan.Skipped {
			fmt.Fprintf(&b, "- skipped %s: %s\n", skip.Name, skip.Reason)
		}
		fmt.Fprintf(&b, "Run `/extensions update all yes` to update all %d. Updates that need your review stay staged for "+
			"/extensions update <extension>.", len(plan.Movable))
		return b.String()
	}
	b.WriteString("**Summary**\n")
	marks := map[string]string{extensions.OutcomeUpdated: "updated", extensions.OutcomeCurrent: "already current",
		extensions.OutcomeReview: "needs review", extensions.OutcomeFailed: "failed"}
	for _, done := range plan.Outcomes {
		line := "- " + marks[done.Status] + ": " + done.Name
		if done.Detail != "" {
			line += " (" + done.Detail + ")"
		}
		b.WriteString(line + "\n")
		if said := hint(done.Activation); said != "" {
			b.WriteString("  " + strings.ReplaceAll(strings.TrimPrefix(said, "\n"), "\n", "\n  ") + "\n")
		}
	}
	for _, skip := range plan.Skipped {
		fmt.Fprintf(&b, "- skipped %s: %s\n", skip.Name, skip.Reason)
	}
	return strings.TrimRight(b.String(), "\n")
}

// hint renders what an extension that just loaded does now, as lines that follow an install, update, or enable message: what is live in the
// open sessions, servers that did not connect, what waits for the next reply, and why the extension did not load. It is empty when there is
// nothing to say.
func hint(a *extensions.Activation) string {
	if a == nil {
		return ""
	}
	if a.Failed != "" {
		return "\n" + a.Name + " did not load: " + strs.Full(a.Failed)
	}
	var lines []string
	tools := 0
	for _, server := range a.Servers {
		if server.Connected {
			tools += server.Tools
		}
	}
	if tools > 0 || len(a.Skills) > 0 {
		lines = append(lines, fmt.Sprintf("Live in open sessions now: %d MCP tools and %d skills.", tools, len(a.Skills)))
	}
	for _, server := range a.Servers {
		if !server.Connected {
			lines = append(lines, "MCP server "+server.Name+" did not connect: "+strs.Full(cmp.Or(server.Error, "unknown error")))
		}
	}
	if live := slices.Concat(a.Commands, a.Hooks, a.Apps, a.Locales); len(live) > 0 {
		lines = append(lines, "Active now: "+strings.Join(live, ", ")+".")
	}
	var later []string
	if len(a.Tools) > 0 {
		later = append(later, fmt.Sprintf("%d tools", len(a.Tools)))
	}
	if len(a.Prompts) > 0 {
		later = append(later, fmt.Sprintf("%d prompt sections", len(a.Prompts)))
	}
	if len(later) > 0 {
		lines = append(lines, "Open sessions pick up "+strings.Join(later, " and ")+" with their next reply.")
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

// shortened trims a commit or digest for display.
func shortened(revision string) string {
	if len(revision) > 12 {
		return revision[:12]
	}
	return revision
}

// idle lists idle tasks, or pauses or resumes one: idle [extension] [pause|resume <task>].
func (v *Verbs) idle(cfg *config.Config, words []strs.Word) (string, error) {
	var args []string
	for _, word := range words {
		args = append(args, word.Text)
	}
	host := v.service.host
	if len(args) >= 2 && (strings.EqualFold(args[1], "pause") || strings.EqualFold(args[1], "resume")) {
		if len(args) != 3 {
			return "", fmt.Errorf("Name the task to %s: /extensions idle %s %s <task>.", strings.ToLower(args[1]), args[0], strings.ToLower(args[1]))
		}
		paused := strings.EqualFold(args[1], "pause")
		state, err := host.PauseIdleTask(cfg, args[0], args[2], paused)
		if err != nil {
			return "", err
		}
		if paused {
			return "Paused idle task " + state.Extension + ":" + state.Task + ".", nil
		}
		return "Resumed idle task " + state.Extension + ":" + state.Task + ".", nil
	}
	if len(args) > 1 {
		return "", fmt.Errorf("Use /extensions idle [extension] [pause|resume <task>].")
	}
	extension := ""
	if len(args) == 1 {
		extension = args[0]
	}
	states := host.IdleTasks(cfg, extension)
	if len(states) == 0 {
		return "No extension idle tasks have run or registered in this profile.", nil
	}
	var b strings.Builder
	b.WriteString("**Extension idle tasks**\n")
	for _, state := range states {
		status := state.Status
		switch {
		case state.Paused:
			status = "paused"
		case status == "":
			status = "waiting"
		}
		fmt.Fprintf(&b, "- %s:%s  %s  runs %d  last %s  next %s\n", state.Extension, state.Task, status, state.Runs, when(state.Last),
			when(state.Next))
		if state.Error != "" {
			b.WriteString("    " + state.Error + "\n")
		} else if state.Summary != "" {
			b.WriteString("    " + state.Summary + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// when formats a time for a listing, or a dash when unknown.
func when(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Local().Format("2006-01-02 15:04")
}

// signIns lists the OAuth sign-ins extensions declare.
func (v *Verbs) signIns(cfg *config.Config, words []strs.Word) (string, error) {
	extension := ""
	if len(words) > 0 {
		extension = words[0].Text
	}
	states, err := v.service.host.SignIns(cfg, extension)
	if err != nil {
		return "", err
	}
	if len(states) == 0 {
		return "No installed extension declares an OAuth sign-in.", nil
	}
	var b strings.Builder
	b.WriteString("**Extension sign-ins**\n")
	for _, state := range states {
		fmt.Fprintf(&b, "- %s:%s  %s  hosts %s\n", state.Extension, state.ID, strings.ReplaceAll(state.State, "_", " "),
			strings.Join(state.Hosts, ", "))
		if state.State == extensions.SignedIn && !state.Expires.IsZero() {
			b.WriteString("    access token valid until " + when(state.Expires) + "\n")
		} else if state.Detail != "" && state.State != extensions.SignedIn {
			b.WriteString("    " + state.Detail + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// signIn starts a browser sign-in, or signs out of or refreshes a stored one: signin|signout|refresh <extension>:<client>.
func (v *Verbs) signIn(ctx context.Context, cfg *config.Config, verb string, words []strs.Word) (string, error) {
	if len(words) != 1 {
		return "", fmt.Errorf("Name the sign-in as <extension>:<client>, for example /extensions %s mail:google.", verb)
	}
	extension, id, ok := strings.Cut(words[0].Text, ":")
	if !ok || extension == "" || id == "" {
		return "", fmt.Errorf("Name the sign-in as <extension>:<client>, for example /extensions %s mail:google.", verb)
	}
	host := v.service.host
	switch verb {
	case "signout":
		if _, err := host.SignOut(ctx, cfg, extension, id); err != nil {
			return "", err
		}
		return "Signed out of " + extension + ":" + id + "; the grant was removed from this profile.", nil
	case "refresh":
		if _, err := host.RefreshSignIn(ctx, cfg, extension, id); err != nil {
			return "", err
		}
		return "Refreshed the " + extension + ":" + id + " sign-in.", nil
	}
	if !terminalSurface(ctx) {
		return "", fmt.Errorf("/extensions signin opens a browser on the computer running icebath, so run it from a terminal session on that " +
			"computer, or sign in from an app's extension settings.")
	}
	opened := make(chan string, 1)
	failed := make(chan error, 1)
	host.Go(func() {
		state, err := host.SignIn(host.Context(), cfg, extension, id, func(address, text string) error {
			opened <- text + "\nOpen this address in a browser on the computer running icebath to sign in, then run /extensions signins " +
				"to check the result: " + address
			return nil
		})
		if err != nil {
			select {
			case failed <- err:
			default:
			}
			log.Warn().Str("extension", extension).Str("client", id).Err(err).Msg("Extension sign-in failed")
			return
		}
		log.Info().Str("extension", state.Extension).Str("client", state.ID).Msg("Extension sign-in stored")
	})
	select {
	case text := <-opened:
		return text, nil
	case err := <-failed:
		return "", err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// surfaceKey tags a slash command's context with the client surface it came from.
type surfaceKey struct{}

// FromSurface tags ctx with the client surface a slash command came from ("tui", a chat app name, and so on).
func FromSurface(ctx context.Context, surface string) context.Context {
	return context.WithValue(ctx, surfaceKey{}, strings.ToLower(strings.TrimSpace(surface)))
}

// terminalSurface reports whether the command came from a terminal on the computer running icebath, where a browser sign-in can reach the
// loopback redirect. A chat app, a scheduled run, or another remote surface cannot.
func terminalSurface(ctx context.Context) bool {
	surface, tagged := ctx.Value(surfaceKey{}).(string)
	return !tagged || surface == "" || surface == "tui" || surface == "cli"
}

// presence reports whether the programs the named catalog extensions drive are installed, or for the picks for new users without names.
func (v *Verbs) presence(ctx context.Context, cfg *config.Config, words []strs.Word) string {
	host := v.service.host
	var states []extensions.PresenceState
	if len(words) == 0 {
		states = host.Onboarding(ctx, cfg)
	} else {
		var names []string
		for _, word := range words {
			names = append(names, word.Text)
		}
		states = host.Presence(ctx, cfg, names)
	}
	if len(states) == 0 {
		return "No matching catalog extension runs on this computer."
	}
	var b strings.Builder
	for _, state := range states {
		line := "- " + state.Title + ": " + strings.ReplaceAll(state.State, "_", " ")
		if state.Sentence != "" {
			line += " (" + state.Sentence + ")"
		}
		b.WriteString(line + "\n")
		if state.Disclosure != "" {
			b.WriteString("    Disclosure: " + state.Disclosure + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
