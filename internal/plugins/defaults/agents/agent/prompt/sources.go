package prompt

import (
	"context"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The context files the prompt considers, in the order it takes them, with what became of each: the project's files by the walk the prompt
// reads them by, then the profile's SOUL.md. Nothing is built, told or flagged, and a session with project rules off lists none
func (s sections) Sources(ctx context.Context, env *prompt.Env) ([]prompt.Source, error) {
	if env.IgnoreRules {
		return nil, nil
	}
	quiet := *env
	quiet.Note, quiet.Flagged = nil, nil
	var out []prompt.Source
	if env.Cwd != "" {
		cwd := fsx.Resolved(env.Cwd)
		root := gitRoot(cwd)
		won := false
		for kind := range InstructionFiles {
			found := s.found(ctx, &quiet, cwd, root, kind)
			// The first kind with a file holding text is the one the prompt carries, and every file with text of a later kind is shadowed
			var statuses []prompt.SourceStatus
			if !won && hasText(found) {
				won = true
				_, statuses = render(&quiet, cwd, kind, found)
			}
			for i, file := range found {
				status := prompt.SourceShadowed
				switch {
				case file.refused:
					status = prompt.SourceSkipped
				case file.unreadable:
					status = prompt.SourceUnreadable
				case file.text == "":
					status = prompt.SourceEmpty
				case statuses != nil:
					status = statuses[i]
				}
				out = append(out, source(file.label, file.path, file.text, status))
			}
		}
	}
	if soul, ok := soulSource(ctx, &quiet); ok {
		out = append(out, soul)
	}
	return out, nil
}

// Whether any of the files holds text
func hasText(found []candidate) bool {
	for _, file := range found {
		if file.text != "" {
			return true
		}
	}
	return false
}

// The row of the profile's SOUL.md as the identity takes it, false when the profile has none: flagged when the scanner finds an injection
// in the user's own file, blocked when the profile's distribution owns it
func soulSource(ctx context.Context, env *prompt.Env) (prompt.Source, bool) {
	soul := soulPath(env)
	if !fsx.Exists(soul) {
		return prompt.Source{}, false
	}
	text, ok := read(ctx, env, soul)
	text = strings.TrimSpace(text)
	status := prompt.SourceLoaded
	switch {
	case !ok:
		status = prompt.SourceUnreadable
	case text == "":
		status = prompt.SourceEmpty
	case len(prompt.Threats(text, prompt.Context)) > 0:
		status = prompt.SourceFlagged
		if !ownSoul(filepath.Dir(soul)) {
			status = prompt.SourceBlocked
		}
	case utf8.RuneCountInString(text) > limit(env):
		status = prompt.SourceTruncated
	}
	return source(soulFile, soul, text, status), true
}

// The row of a context file: its size in characters and estimated tokens, and its status
func source(label, path, text string, status prompt.SourceStatus) prompt.Source {
	return prompt.Source{Label: label, Path: path, Chars: utf8.RuneCountInString(text), Tokens: contexts.EstimateText(text), Status: status}
}
