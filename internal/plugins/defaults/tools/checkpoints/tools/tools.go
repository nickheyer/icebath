package tools

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// registrant snapshots projects once per model turn before tool edits and records modified files for /rollback.
type registrant struct {
	tools    *tools.Registry
	terminal *terminal.Terminal
	mu       sync.Mutex
	// Project snapshots already taken for the current turn, keyed by session and directory.
	taken map[string]map[string]string
	// Active shell commands that may modify files, keyed by tool call ID.
	commands map[string]command
	// Projects currently running an initial background snapshot.
	priming map[string]bool
}

type command struct {
	dir, sha string
}

// Register hooks checkpoint snapshot tracking into the tool registry and returns a session cleanup callback.
func Register(registry *tools.Registry, host *terminal.Terminal) func(session string) {
	r := &registrant{tools: registry, terminal: host, taken: map[string]map[string]string{}, commands: map[string]command{},
		priming: map[string]bool{}}
	registry.Register(r)
	return r.forget
}

func (r *registrant) Tools() []tools.Def { return nil }

// Stepped clears per-turn snapshot tracking when a new model turn starts.
func (r *registrant) Stepped(session string) {
	r.forget(session)
}

func (r *registrant) forget(session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.taken, session)
}

// Shell command patterns that create, overwrite, or delete files.
var destructive = regexp.MustCompile("(?:^|\\s|&&|\\|\\||;|`|\\()(?:rm\\s|rmdir\\s|mkdir\\s|touch\\s|tee\\s|patch\\s|cp\\s|install\\s|mv\\s|ln\\s|unlink\\s|chmod\\s|chown\\s|sed\\s+-i|perl\\s+-[^\\s]*i|truncate\\s|dd\\s|shred\\s|gofmt\\s|python3?\\s|node\\s|ruby\\s|npm\\s|pnpm\\s|yarn\\s|pip3?\\s|uv\\s|cargo\\s|git\\s+(?:reset|clean|checkout|restore|apply|merge|rebase|cherry-pick|revert|stash|pull|am)\\b)")

// Shell output redirection that overwrites or appends to a file while ignoring fd duplications and arrow tokens.
var overwrite = regexp.MustCompile(`(?:^|[^<>=-])>>?\s*[^>&\s]`)

// changes reports whether a shell command appears to modify or delete files.
func changes(command string) bool {
	return command != "" && (destructive.MatchString(command) || overwrite.MatchString(command))
}

// store returns the checkpoint store when enabled and supported by the terminal backend.
func (r *registrant) store(call *tools.Call) *checkpoints.Store {
	store := checkpoints.Open(call.Env.Config)
	// A hosted profile's files live in its sandbox, so no snapshot of this machine's files is taken before its edits.
	if !store.Enabled() || checkpoints.Hosted(call.Env.Config) != "" {
		return nil
	}
	backend, err := r.terminal.Configured(call.Env.Config)
	if err != nil || checkpoints.Refusal(backend) != "" {
		return nil
	}
	return store
}

// resolve resolves path relative to the session's current directory or working directory.
func (r *registrant) resolve(call *tools.Call, path string) string {
	path = fsx.ExpandHome(strings.TrimSpace(path))
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	base := r.terminal.Folder(call.Env.Config, call.SessionID)
	if base == "" {
		base = call.Env.Cwd
	}
	return filepath.Join(base, path)
}

// namespaced reports whether path uses a Windows \\?\ or \\.\ prefix.
func namespaced(path string) bool {
	return strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`)
}

// take creates at most one snapshot per project for the current turn.
func (r *registrant) take(session string, store *checkpoints.Store, dir, reason string) string {
	r.mu.Lock()
	if sha, done := r.taken[session][dir]; done {
		r.mu.Unlock()
		return sha
	}
	if r.taken[session] == nil {
		r.taken[session] = map[string]string{}
	}
	r.taken[session][dir] = ""
	r.mu.Unlock()
	sha := store.Take(dir, reason)
	r.mu.Lock()
	if r.taken[session] != nil {
		r.taken[session][dir] = sha
	}
	r.mu.Unlock()
	return sha
}

// prime starts an initial background snapshot so subsequent turn snapshots are incremental.
func (r *registrant) prime(profile string, store *checkpoints.Store, project string) {
	if project == "" || store.Primed(project) {
		return
	}
	key := profile + "\x00" + project
	r.mu.Lock()
	if r.priming[key] {
		r.mu.Unlock()
		return
	}
	r.priming[key] = true
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.priming, key)
			r.mu.Unlock()
		}()
		store.Take(project, "Before a session's first change")
	}()
}

// Dispatched snapshots affected project directories before write tools or destructive shell commands run.
func (r *registrant) Dispatched(call *tools.Call) {
	store := r.store(call)
	if store == nil {
		return
	}
	// Warm up the initial snapshot on any tool call so later writes stay fast.
	r.prime(call.Env.Config.Profile(), store, store.Project(r.resolve(call, ".")))
	if call.Name == "terminal" {
		text, _ := call.Args["command"].(string)
		dir := ""
		if workdir, _ := call.Args["workdir"].(string); strings.TrimSpace(workdir) != "" {
			dir = r.resolve(call, workdir)
		} else {
			dir = r.resolve(call, ".")
		}
		project := store.Project(dir)
		sha := ""
		if changes(text) {
			reason := "before terminal: " + strs.Line(text)
			sha = r.take(call.SessionID, store, project, reason)
		} else if snapshots := store.Snapshots(context.Background(), project); len(snapshots) > 0 {
			sha = snapshots[0]
		}
		if sha != "" {
			r.mu.Lock()
			r.commands[call.ToolCallID] = command{project, sha}
			r.mu.Unlock()
		}
		return
	}
	def, ok := r.tools.Def(call.Name)
	if !ok || def.Paths == nil {
		return
	}
	paths, writes := def.Paths(call.Env, call.Args)
	if !writes {
		return
	}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || namespaced(path) {
			continue
		}
		r.take(call.SessionID, store, store.Project(r.resolve(call, path)), "before "+call.Name)
	}
}

// Finished records files modified by write tools or destructive shell commands.
func (r *registrant) Finished(call *tools.Call, result string) {
	r.mu.Lock()
	ran, shell := r.commands[call.ToolCallID]
	delete(r.commands, call.ToolCallID)
	r.mu.Unlock()
	store := r.store(call)
	if store == nil {
		return
	}
	if shell {
		store.RecordSince(ran.dir, ran.sha)
		return
	}
	def, ok := r.tools.Def(call.Name)
	if !ok {
		return
	}
	for _, path := range tools.Landed(def, call, result) {
		if !namespaced(path) {
			store.Record(r.resolve(call, path))
		}
	}
}

// Groups places checkpoint settings under the Files tool group.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Files", Sections: []string{checkpointsconfig.Key}}}
}
