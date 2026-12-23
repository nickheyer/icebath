package prompt

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Maximum character budget for a directory instruction hint.
const hintChars = 32000

// Hint returns the first non-empty instruction file in folder admitted by admit, along with its raw text and scanned/truncated display text. Returns false if no admitted instruction file contains text.
func Hint(ctx context.Context, cfg *config.Config, folder string, admit func(path string) bool) (string, string, string, bool) {
	// A hosted profile's folders are in its sandbox, so no hint is read from this machine.
	if hosted(cfg) {
		return "", "", "", false
	}
	env := &prompt.Env{Config: cfg}
	var candidates []string
	for kind, names := range InstructionFiles {
		for _, name := range names {
			candidates = append(candidates, filepath.Join(folder, name))
		}
		if kind == cursorKind {
			candidates = append(candidates, CursorRuleFiles(folder)...)
		}
	}
	most := hintChars
	if set := cfg.GetInt(agentconfig.ContextFileMaxChars); set > 0 {
		most = min(most, set)
	}
	for _, path := range candidates {
		target := fsx.Resolved(path)
		if !fsx.IsFile(path) || !admit(target) {
			continue
		}
		text, _ := read(ctx, env, target)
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
