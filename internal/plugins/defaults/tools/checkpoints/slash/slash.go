package slash

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

type commands struct {
	sessions *sessions.Registry
	terminal *terminal.Terminal
}

func Register(registry *slash.Registry, stores *sessions.Registry, host *terminal.Terminal) {
	registry.Register(commands{sessions: stores, terminal: host})
}

// Usage of /rollback, as its help and its refusals name it
const usage = "[list | diff [N] | <N> [file] [--all]]"

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "rollback", Usage: usage, Help: "Restore files from a checkpoint",
		Run: c.rollback}}
}

// Lists the checkpoints of the session's project, shows what changed since one, or restores the project or one file of it to one: the
// files the user changed since kept unless --all is given. The session is read with its own settings, so the store and snapshots are those of
// its profile
func (c commands) rollback(ctx context.Context, call *slash.Call) (string, error) {
	scope, err := server.Scope(ctx, call.Config, c.sessions, c.terminal, call.SessionID)
	if err != nil {
		return "", err
	}
	if !scope.Enabled() {
		return checkpoints.NotEnabled, nil
	}
	all := false
	var words []string
	for _, word := range strings.Fields(call.Argument) {
		if lower := strings.ToLower(word); lower == "--all" || lower == "--force" {
			all = true
			continue
		}
		words = append(words, word)
	}
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	switch first {
	case "", "list", "ls":
		listing := list(scope.List(ctx, scope.Directory), scope.Directory)
		if scope.Refusal != "" {
			return scope.Refusal + "\n" + listing, nil
		}
		return listing, nil
	case "diff":
		reference := ""
		if len(words) > 1 {
			reference = words[1]
		}
		return c.diff(ctx, scope, reference)
	}
	if scope.Refusal != "" {
		return scope.Refusal, nil
	}
	// A restore asked for is carried out whole however the call fares, the lookup of its snapshot among them
	hashes := scope.Snapshots(context.WithoutCancel(ctx), scope.Directory)
	if len(hashes) == 0 {
		return none(scope.Directory), nil
	}
	sha, err := checkpoints.Pick(hashes, words[0])
	if err != nil {
		return "", err
	}
	file := strings.Join(words[1:], " ")
	restored, err := scope.Restore(scope.Directory, sha, file, file == "" && !all)
	if err != nil {
		return "", err
	}
	return strings.Join(server.Report(server.Restored(restored)), "\n"), nil
}

// What changed in the project since the checkpoint, or since the oldest kept for none, its stat and a diff cut to a chat message
func (c commands) diff(ctx context.Context, scope *checkpoints.Scope, reference string) (string, error) {
	if scope.Refusal != "" {
		return scope.Refusal, nil
	}
	diff, sha, err := server.Diff(ctx, scope, reference)
	if err != nil {
		return "", err
	}
	if diff.Empty && sha == "" {
		return none(scope.Directory), nil
	}
	if diff.Empty {
		return "No changes since checkpoint " + sha[:min(8, len(sha))] + ".", nil
	}
	var parts []string
	if diff.Stat != "" {
		parts = append(parts, "```\n"+diff.Stat+"\n```")
	}
	if diff.Patch != "" {
		// The whole diff goes: a chat app's gateway splits a long answer into as many messages as it needs
		parts = append(parts, "```diff\n"+diff.Patch+"\n```")
	}
	return strings.Join(parts, "\n\n"), nil
}

// What /rollback says when the folder has no checkpoint yet
func none(directory string) string {
	return "There are no checkpoints for " + directory + " yet."
}

// list returns a numbered Markdown list of the checkpoints, then a Markdown list of their commands. Every app lays out Markdown lists with
// its own list spacing.
func list(entries []checkpoints.Entry, directory string) string {
	if len(entries) == 0 {
		return none(directory)
	}
	lines := []string{"Checkpoints for " + directory + ":", ""}
	for i, entry := range entries {
		parts := []string{"`" + entry.Short + "`", render.When(entry.When), entry.Reason}
		if entry.Files != 0 {
			parts = append(parts, strs.Count(entry.Files, "file")+" changed, "+strs.Count(entry.Insertions, "line")+" added, "+
				strs.Number(float64(entry.Deletions))+" removed")
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")))
	}
	lines = append(lines, "",
		"- `/rollback <N>`: restore your files to checkpoint N",
		"- `/rollback diff <N>`: show the changes since checkpoint N",
		"- `/rollback diff`: show every change since the oldest checkpoint",
		"- `/rollback <N> <file>`: restore one file from checkpoint N")
	return strings.Join(lines, "\n")
}
