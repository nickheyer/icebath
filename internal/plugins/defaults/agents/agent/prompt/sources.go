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

// Sources returns metadata and statuses for all candidate project context files and SOUL.md without emitting notifications or threat flags.
func (s sections) Sources(ctx context.Context, env *prompt.Env) ([]prompt.Source, error) {
	if env.IgnoreRules {
		return nil, nil
	}
	quiet := *env
	quiet.Note, quiet.Flagged = nil, nil
	var out []prompt.Source
	if env.Cwd != "" && !hosted(env.Config) {
		cwd := fsx.Resolved(env.Cwd)
		root := gitRoot(cwd)
		won := false
		for kind := range InstructionFiles {
			found := s.found(ctx, &quiet, cwd, root, kind)
			// Only the first instruction kind with non-empty text is loaded, and later kinds are shadowed.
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

// Reports whether any candidate contains non-empty text.
func hasText(found []candidate) bool {
	for _, file := range found {
		if file.text != "" {
			return true
		}
	}
	return false
}

// Returns the prompt source entry for SOUL.md, flagging user-owned threats and blocking distribution-owned files.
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

// Builds a prompt.Source entry with rune and estimated token counts.
func source(label, path, text string, status prompt.SourceStatus) prompt.Source {
	return prompt.Source{Label: label, Path: path, Chars: utf8.RuneCountInString(text), Tokens: contexts.EstimateText(text), Status: status}
}
