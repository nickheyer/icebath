package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum ancestor folders checked per path for subdirectory hints.
	ancestors = 5
	// Prefix line introducing a discovered subdirectory instruction file.
	marker = "[Subdirectory context discovered: "
)

var (
	// Tool argument keys that may contain a target file or directory path.
	pathArguments = []string{"path", "file_path", "workdir", "cwd"}
	// Shell directory-change builtins and command-separating tokens.
	navigation = []string{"cd", "pushd"}
	operators  = []string{"&&", "||", "|", ";", "&", ";;", "|&", "(", ")"}
	// Shell operators that may appear unspaced inside a token, compiled on first use.
	joined = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`&&|\|\||;;|\|&|[;|&()]`) })
	// Home and container root directories excluded from subdirectory hint scanning.
	containerHomes = []string{"/home", "/root", "/workspace"}
	// Path segments identifying a sandbox-mounted home directory.
	mountedHomes = []string{".home", "host-home", "host_home"}
)

// visit tracks subdirectory hints already inspected and injected for a session.
type visit struct {
	mu      sync.Mutex
	root    string
	home    bool
	loaded  map[string]bool
	digests map[string]bool
}

// Add returns subdirectory instruction hints for folders accessed by a tool call for the first time in the session.
func (h *Hints) Add(ctx context.Context, def tools.Def, call *tools.Call, _ string) string {
	env := call.Env
	// A hosted profile's folders are in its sandbox, so no folder of this machine is looked at for hints.
	if env == nil || env.Config == nil || call.SessionID == "" || strings.TrimSpace(env.Cwd) == "" || env.Hosted() {
		return ""
	}
	cfg := env.Config
	// Subagents inherit the parent's SubdirectoryHints setting with IgnoreRules enabled.
	if !cfg.GetBool(agentconfig.SubdirectoryHints) || cfg.GetBool(agentconfig.IgnoreRules) && env.Delegated == nil {
		return ""
	}
	paths, command := reached(def, call)
	if len(paths) == 0 && command == "" {
		return ""
	}
	v := h.visiting(ctx, cfg, call.SessionID, env.Cwd)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.home {
		return ""
	}
	var folders []string
	seen := map[string]bool{}
	for _, path := range paths {
		v.candidates(path, &folders, seen)
	}
	if command != "" {
		for _, path := range commanded(command) {
			v.candidates(path, &folders, seen)
		}
	}
	var hints []string
	for _, folder := range folders {
		if hint := h.load(ctx, cfg, v, folder); hint != "" {
			hints = append(hints, hint)
		}
	}
	return strings.Join(hints, "\n\n")
}

// reached extracts target paths and any shell command string from a tool call.
func reached(def tools.Def, call *tools.Call) ([]string, string) {
	var paths []string
	if def.Paths != nil && call.Args != nil {
		named, _ := def.Paths(call.Env, call.Args)
		paths = append(paths, named...)
	}
	for _, key := range pathArguments {
		if value, ok := call.Args[key].(string); ok && strings.TrimSpace(value) != "" {
			paths = append(paths, value)
		}
	}
	command := ""
	switch {
	case def.Runs == tools.RunsCommands && def.Shell != nil:
		if text, folder, ok := def.Shell(call); ok {
			command = text
			if strings.TrimSpace(folder) != "" {
				paths = append(paths, folder)
			}
		}
	case def.Runs == tools.RunsCommands:
		command, _ = call.Args["command"].(string)
	}
	return paths, command
}

// commanded extracts directory targets from cd/pushd commands and path-like tokens in a shell command.
func commanded(command string) []string {
	words, err := strs.Shell(command)
	if err != nil {
		words = strings.Fields(command)
	}
	// Split attached shell operators into separate tokens so "cd sub&&ls" still detects "sub".
	var split []string
	joins := joined()
	for _, word := range words {
		at := 0
		for _, found := range joins.FindAllStringIndex(word, -1) {
			if found[0] > at {
				split = append(split, word[at:found[0]])
			}
			split = append(split, word[found[0]:found[1]])
			at = found[1]
		}
		if at < len(word) {
			split = append(split, word[at:])
		}
	}
	var out []string
	start := true
	for i, word := range split {
		if slices.Contains(operators, word) {
			start = true
			continue
		}
		if start && slices.Contains(navigation, word) {
			for _, next := range split[i+1:] {
				if slices.Contains(operators, next) {
					break
				}
				if !strings.HasPrefix(next, "-") {
					out = append(out, next)
					break
				}
			}
		}
		start = false
	}
	for _, word := range split {
		if slices.Contains(operators, word) || strings.HasPrefix(word, "-") || strings.HasPrefix(word, "http://") ||
			strings.HasPrefix(word, "https://") || strings.HasPrefix(word, "git@") || !strings.ContainsAny(word, "/.") {
			continue
		}
		out = append(out, word)
	}
	return out
}

// visiting returns the hint state for a session, re-anchoring when the session moves to a different project directory.
func (h *Hints) visiting(ctx context.Context, cfg *config.Config, session, cwd string) *visit {
	root := fsx.Resolved(cwd)
	h.mu.Lock()
	v, ok := h.visits[session]
	h.mu.Unlock()
	if ok {
		v.mu.Lock()
		same := v.root == root
		v.mu.Unlock()
		if same || !fsx.IsDir(root) || homeLike(root) {
			return v
		}
		// Re-anchor hint tracking when the session moves to another project directory.
		moved := h.anchor(ctx, cfg, root)
		h.mu.Lock()
		h.visits[session] = moved
		h.mu.Unlock()
		return moved
	}
	v = h.anchor(ctx, cfg, root)
	h.recall(ctx, cfg, session, v)
	h.mu.Lock()
	defer h.mu.Unlock()
	if kept, ok := h.visits[session]; ok {
		return kept
	}
	h.visits[session] = v
	return v
}

// anchor initializes a visit at root, marking root and its own instruction file as already loaded.
func (h *Hints) anchor(ctx context.Context, cfg *config.Config, root string) *visit {
	v := &visit{root: root, home: homeLike(root), loaded: map[string]bool{root: true}, digests: map[string]bool{}}
	if _, text, _, ok := agentprompt.Hint(ctx, cfg, root, h.admit(cfg, root)); ok {
		v.digests[digest(text)] = true
	}
	return v
}

// recall populates already-injected hints from the session's model transcript so resumed or compacted sessions avoid duplicates.
func (h *Hints) recall(ctx context.Context, cfg *config.Config, session string, v *visit) {
	store, err := h.sessions.Of(cfg)
	if err != nil {
		return
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Could not load prior subdirectory hints for session")
		return
	}
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_TOOL || !strings.Contains(message.GetText(), marker) {
			continue
		}
		for line := range strings.Lines(message.GetText()) {
			named, ok := strings.CutPrefix(strings.TrimSpace(line), marker)
			if !ok || !strings.HasSuffix(named, "]") {
				continue
			}
			file := fsx.ExpandHome(strings.TrimSuffix(named, "]"))
			if !filepath.IsAbs(file) {
				file = filepath.Join(v.root, file)
			}
			folder := filepath.Dir(fsx.Resolved(file))
			v.loaded[folder] = true
			if _, text, _, ok := agentprompt.Hint(ctx, cfg, folder, h.admit(cfg, v.root)); ok {
				v.digests[digest(text)] = true
			}
		}
	}
}

// admit reports whether a hint file stays within root and passes tool read guards.
func (h *Hints) admit(cfg *config.Config, root string) func(path string) bool {
	return func(path string) bool {
		return fsx.Within(path, root) && h.guards.Unreadable(cfg, path) == ""
	}
}

// digest returns the hex SHA-256 hash of text for deduplicating identical hint files.
func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// candidates appends unvisited ancestor folders within root (up to the depth limit), skipping broad-scan-ignored directories.
func (v *visit) candidates(named string, out *[]string, seen map[string]bool) {
	path := fsx.ExpandHome(strings.TrimSpace(named))
	if path == "" {
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(v.root, path)
	}
	path = fsx.Resolved(path)
	if suffixed(filepath.Base(path)) || fsx.IsFile(path) {
		path = filepath.Dir(path)
	}
	for range ancestors {
		if v.loaded[path] {
			break
		}
		if v.subfolder(path) && !seen[path] {
			seen[path] = true
			*out = append(*out, path)
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
}

// suffixed reports whether name looks like a file name with an extension.
func suffixed(name string) bool {
	trimmed := strings.TrimLeft(name, ".")
	at := strings.LastIndexByte(trimmed, '.')
	return at > 0 && at < len(trimmed)-1
}

// subfolder reports whether path is an unvisited directory inside root without skipped path segments.
func (v *visit) subfolder(path string) bool {
	if v.loaded[path] || !fsx.IsDir(path) || !fsx.Within(path, v.root) {
		return false
	}
	rel, err := filepath.Rel(v.root, path)
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if tools.Skipped(part) {
			return false
		}
	}
	return true
}

// load reads and formats the instruction hint for folder if it has not been sent yet.
func (h *Hints) load(ctx context.Context, cfg *config.Config, v *visit, folder string) string {
	v.loaded[folder] = true
	path, text, shown, ok := agentprompt.Hint(ctx, cfg, folder, h.admit(cfg, v.root))
	if !ok {
		return ""
	}
	sum := digest(text)
	if v.digests[sum] {
		h.count(OutcomeRepeated, path)
		return ""
	}
	v.digests[sum] = true
	outcome := OutcomeGiven
	switch {
	case strings.HasPrefix(shown, agentprompt.BlockedMark):
		outcome = OutcomeBlocked
	case strings.Contains(shown, agentprompt.CutMark) && !strings.Contains(text, agentprompt.CutMark):
		outcome = OutcomeCut
	}
	h.count(outcome, path)
	return marker + shownPath(path, v.root) + "]\n" + shown
}

// shownPath formats path relative to root when possible, or with a ~ home prefix.
func shownPath(path, root string) string {
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return fsx.Tilde(path)
}

// homeLike reports whether dir is a user or container home directory where recursive hints should be skipped.
func homeLike(dir string) bool {
	if home, err := os.UserHomeDir(); err == nil && home != "" && dir == fsx.Resolved(home) {
		return true
	}
	for _, folder := range containerHomes {
		if dir == folder || filepath.Dir(dir) == folder {
			return true
		}
	}
	for part := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if slices.Contains(mountedHomes, part) {
			return true
		}
	}
	return false
}
