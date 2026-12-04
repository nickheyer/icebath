package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Folders a path's own and those above it a call is hinted with at most
	ancestors = 5
	// Line a hint starts with, the instruction file it is of after it
	marker = "[Subdirectory context discovered: "
)

var (
	// Arguments of any tool that name a path the call works in
	pathArguments = []string{"path", "file_path", "workdir", "cwd"}
	// Words that start a shell command moving to a folder, and those that end a segment of a command line
	navigation = strs.Set("cd", "pushd")
	operators  = strs.Set("&&", "||", "|", ";", "&", ";;", "|&", "(", ")")
	// Operators a word of a command line may hold run together with what it joins
	joined = regexp.MustCompile(`&&|\|\||;;|\|&|[;|&()]`)
	// Folders a home or a container's home stands in, which a session falls back to rather than works in as a project
	containerHomes = []string{"/home", "/root", "/workspace"}
	// Parts of a path that mark a home mounted into a sandbox
	mountedHomes = strs.Set(".home", "host-home", "host_home")
)

// What one session was hinted: the folder it works in, which every folder is seen from, whether that is a home rather than a project, the
// folders tried and the texts given
type visit struct {
	mu      sync.Mutex
	root    string
	home    bool
	loaded  map[string]bool
	digests map[string]bool
}

// Hints of the folders the call reaches for the first time in its session, and of those between each and the session's folder, the deepest
// first: what a tool says of the paths it works on, the path arguments any tool takes, and for a shell the folders a command moves to and
// the paths it names. Nothing where the settings turn hints or project rules off, or for a call of no session
func (h *Hints) Add(ctx context.Context, def tools.Def, call *tools.Call, _ string) string {
	env := call.Env
	if env == nil || env.Config == nil || call.SessionID == "" || strings.TrimSpace(env.Cwd) == "" {
		return ""
	}
	cfg := env.Config
	// A subagent always has IgnoreRules on. Its spawn copies the parent's hints choice into SubdirectoryHints.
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

// Paths a call works on as its tool says, and as the path arguments name them. And the command line of a tool that runs shell commands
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
	if def.Icon == tools.IconShell && def.Subject == "command" {
		command, _ = call.Args["command"].(string)
	}
	return paths, command
}

// Paths a command line names: the folders a cd or pushd at the start of a segment moves to, and every word with a slash or a dot that is no
// flag, address or git remote
func commanded(command string) []string {
	words, err := strs.Shell(command)
	if err != nil {
		words = strings.Fields(command)
	}
	// Operators run together with words are words of their own, so cd sub&&ls still moves to sub
	var split []string
	for _, word := range words {
		at := 0
		for _, found := range joined.FindAllStringIndex(word, -1) {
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
		if operators[word] {
			start = true
			continue
		}
		if start && navigation[word] {
			for _, next := range split[i+1:] {
				if operators[next] {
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
		if operators[word] || strings.HasPrefix(word, "-") || strings.HasPrefix(word, "http://") || strings.HasPrefix(word, "https://") ||
			strings.HasPrefix(word, "git@") || !strings.ContainsAny(word, "/.") {
			continue
		}
		out = append(out, word)
	}
	return out
}

// The session's visit as its folder stands now: made the first time the session is seen here or after its context was compacted, read back
// from what its model view shows was hinted. Anchored again at a folder of a project the session moved to, a home it moved to left aside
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
		// The session moved to another project: what it was hinted is seen from there again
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

// A visit anchored at the folder: the folder itself counted as tried, the text of its own instruction file counted as given, as the
// project context of the prompt holds it
func (h *Hints) anchor(ctx context.Context, cfg *config.Config, root string) *visit {
	v := &visit{root: root, home: homeLike(root), loaded: map[string]bool{root: true}, digests: map[string]bool{}}
	if _, text, _, ok := agentprompt.Hint(ctx, cfg, root, h.admit(cfg, root)); ok {
		v.digests[digest(text)] = true
	}
	return v
}

// Counts the folders the session's model view shows hinted as tried, and their texts as given, so a session resumed here or compacted
// gives no hint the model still reads
func (h *Hints) recall(ctx context.Context, cfg *config.Config, session string, v *visit) {
	store, err := h.sessions.Of(cfg)
	if err != nil {
		return
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Could not read what the session was hinted before")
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

// Whether a file a hint would read, its links followed, lies in the session's folder and no guard of the tools refuses reading it
func (h *Hints) admit(cfg *config.Config, root string) func(path string) bool {
	return func(path string) bool {
		return fsx.Within(path, root) && h.guards.Unreadable(cfg, path) == ""
	}
}

// Hex sha256 of a text, which tells two copies of one instruction file apart from different ones
func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Adds the folder a path names and those above it, up to the first tried and at most a few, that lie in the session's folder and none of
// whose parts below it is a folder broad scans skip. A path that names a file, by its name or as it is on disk, standing for its folder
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

// Whether a name ends with an extension, as a file's does: a dot after its first character with something after it
func suffixed(name string) bool {
	trimmed := strings.TrimLeft(name, ".")
	at := strings.LastIndexByte(trimmed, '.')
	return at > 0 && at < len(trimmed)-1
}

// Whether a folder is one to hint: there, not tried yet, in the session's folder, and none of its parts below it a folder broad scans skip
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

// The hint of a folder tried for the first time: its first instruction file with text, unless the same text was given already, under the
// line that names the file as seen from the session's folder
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

// Path of a file as a hint names it: from the session's folder, otherwise from the home with ~, otherwise whole
func shownPath(path, root string) string {
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return fsx.Tilde(path)
}

// Whether a folder is a home, or the home of a container, a session falls back to rather than a project it works in, where hints would
// pour in the instruction files of every project below it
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
		if mountedHomes[part] {
			return true
		}
	}
	return false
}
