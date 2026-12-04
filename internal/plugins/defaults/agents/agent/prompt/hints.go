package prompt

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Characters of a folder's instruction file a hint keeps at most, fewer where the project file limit is lower
const hintChars = 32000

// The hint of a folder the agent's work first entered: the first of its instruction files with text, by the one list the prompt reads,
// read as the prompt reads one within its wait, the front matter of an icebath file left out, scanned for what looks like instructions
// slipped in by someone else and cut to what a hint keeps. The file's path, its text before it was scanned and cut, which tells two
// copies apart, and what the model reads of it. false when the folder holds none with text. Admit says whether a file, its links followed,
// may be read for the folder
func Hint(ctx context.Context, cfg *config.Config, folder string, admit func(path string) bool) (string, string, string, bool) {
	env := &prompt.Env{Config: cfg}
	var candidates []string
	for kind, names := range InstructionFiles {
		for _, name := range names {
			candidates = append(candidates, filepath.Join(folder, name))
		}
		if kind == cursorKind {
			matches, _ := filepath.Glob(filepath.Join(folder, CursorRules))
			slices.Sort(matches)
			candidates = append(candidates, matches...)
		}
	}
	most := hintChars
	if set := cfg.GetInt(agentconfig.ContextFileMaxChars); set > 0 {
		most = min(most, set)
	}
	for _, path := range candidates {
		if !fsx.IsFile(path) || !admit(fsx.Resolved(path)) {
			continue
		}
		text, _ := read(ctx, env, path)
		if text = strings.TrimSpace(text); text == "" {
			continue
		}
		name := filepath.Base(path)
		shown := text
		if strings.EqualFold(name, InstructionFiles[icebathKind][0]) || strings.EqualFold(name, InstructionFiles[icebathKind][1]) {
			shown = frontmatterless(text)
		}
		return path, text, cut(env, scan(env, shown, name), name, path, most), true
	}
	return "", "", "", false
}
