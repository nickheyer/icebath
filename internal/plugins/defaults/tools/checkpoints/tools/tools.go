package tools

import (
	"cmp"
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// registrant snapshots projects once per model turn before tool edits and records modified files for /rollback.
type registrant struct {
	tools    *tools.Registry
	terminal *terminal.Terminal
	mu       sync.Mutex
	// Project snapshots taken, or being taken, for the current turn, keyed by session and directory.
	taken map[string]map[string]*snapshot
	// Running commands keyed by call pointer because tool call IDs are only unique per session and synthetic IDs can collide across sessions.
	commands map[*tools.Call]command
	// Projects currently running an initial background snapshot.
	priming map[string]bool
	// Active session configs for sessions with background commands, used to settle records on session cleanup.
	backgrounds map[string]*config.Config
}

// snapshot coordinates a single per-turn project snapshot. id is written (or left empty if skipped) before closing taken so concurrent
// calls wait for the snapshot instead of modifying files mid-read.
type snapshot struct {
	taken chan struct{}
	id    string
}

// command tracks a running command's project directory and pre-command baseline. ended is set if a backgrounded command exits before its
// tool call returns.
type command struct {
	dir      string
	baseline checkpoints.Baseline
	ended    bool
}

// Register attaches checkpoint snapshot tracking to the tool registry and terminal host, returning a session cleanup callback.
func Register(registry *tools.Registry, host *terminal.Terminal) func(session string) {
	r := &registrant{tools: registry, terminal: host, taken: map[string]map[string]*snapshot{}, commands: map[*tools.Call]command{},
		priming: map[string]bool{}, backgrounds: map[string]*config.Config{}}
	registry.Register(r)
	host.Register(ends{r})
	return r.forget
}

// ends adapts registrant to listen for terminal background job exits.
type ends struct {
	r *registrant
}

// Backends returns nil because this registrant only observes background exits.
func (ends) Backends() []terminal.Backend { return nil }

// Exited records file changes made by a finished background command.
func (e ends) Exited(cfg *config.Config, session, call string) {
	e.r.exited(cfg, session, call)
}

func (r *registrant) Tools() []tools.Def { return nil }

// Stepped clears per-turn snapshot tracking when a new model turn starts.
func (r *registrant) Stepped(session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.taken, session)
}

// forget clears per-session snapshot state when a session ends and settles any stopped background commands while leaving still-running
// jobs tracked until they exit.
func (r *registrant) forget(session string) {
	r.mu.Lock()
	delete(r.taken, session)
	cfg := r.backgrounds[session]
	delete(r.backgrounds, session)
	r.mu.Unlock()
	if cfg != nil {
		checkpoints.Open(cfg).Forgo(session, func(call string) bool { return r.terminal.Jobs.Calling(session, call) })
	}
}

// exited records changes for a finished background command. Commands that finish before their tool call returns are settled in Finished.
func (r *registrant) exited(cfg *config.Config, session, call string) {
	// Skip jobs launched without a profile config because no checkpoint store tracks them.
	if cfg == nil {
		return
	}
	r.mu.Lock()
	for running, ran := range r.commands {
		if running.SessionID == session && running.ToolCallID == call {
			ran.ended = true
			r.commands[running] = ran
		}
	}
	r.mu.Unlock()
	checkpoints.Open(cfg).Ended(session, call, func(other string) bool { return r.terminal.Jobs.Calling(other, call) })
}

// Shell command patterns that create, overwrite, or delete files, compiled on first use.
var destructive = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("(?:^|\\s|&&|\\|\\||;|`|\\()(?:rm\\s|rmdir\\s|mkdir\\s|touch\\s|tee\\s|patch\\s|cp\\s|install\\s|mv\\s|ln\\s|unlink\\s|chmod\\s|chown\\s|sed\\s+-i|perl\\s+-[^\\s]*i|truncate\\s|dd\\s|shred\\s|gofmt\\s|python3?\\s|node\\s|ruby\\s|npm\\s|pnpm\\s|yarn\\s|pip3?\\s|uv\\s|cargo\\s|git\\s+(?:reset|clean|checkout|restore|apply|merge|rebase|cherry-pick|revert|stash|pull|am)\\b)")
})

// Shell output redirection that overwrites or appends to a file while ignoring fd duplications and arrow tokens, compiled on first use.
var overwrite = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:^|[^<>=-])>>?\s*[^>&\s]`) })

// changes reports whether a shell command appears to modify or delete files.
func changes(command string) bool {
	return command != "" && (destructive().MatchString(command) || overwrite().MatchString(command))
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

// take creates at most one snapshot per project per turn, waiting up to ctx for an in-flight snapshot so callers do not modify files
// while git is reading them. Snapshots aborted by cancellation or cleared mid-turn are dropped and retaken on the next write.
func (r *registrant) take(ctx context.Context, session string, store *checkpoints.Store, dir, reason string) string {
	for {
		r.mu.Lock()
		held := r.taken[session][dir]
		if held == nil {
			held = &snapshot{taken: make(chan struct{})}
			if r.taken[session] == nil {
				r.taken[session] = map[string]*snapshot{}
			}
			r.taken[session][dir] = held
			r.mu.Unlock()
			defer close(held.taken)
			if held.id = store.Take(ctx, dir, reason); held.id == "" && ctx.Err() != nil {
				r.drop(session, dir, held)
			}
			return held.id
		}
		r.mu.Unlock()
		select {
		case <-held.taken:
		case <-ctx.Done():
			return ""
		}
		if held.id == "" || store.Primed(dir) {
			if r.remembered(session, dir, held) {
				return held.id
			}
			continue
		}
		r.drop(session, dir, held)
	}
}

// remembered reports whether held is still the turn's snapshot of dir for session.
func (r *registrant) remembered(session, dir string, held *snapshot) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.taken[session][dir] == held
}

// drop forgets held as the turn's snapshot of dir for session, unless another took its place.
func (r *registrant) drop(session, dir string, held *snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken[session][dir] == held {
		delete(r.taken[session], dir)
	}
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
		store.Take(context.Background(), project, "Before a session's first change")
	}()
}

// Dispatched warms up the initial snapshot of the session's project on any tool call so later snapshots stay fast.
func (r *registrant) Dispatched(_ context.Context, call *tools.Call) {
	store := r.store(call)
	if store == nil {
		return
	}
	r.prime(call.Env.Config.Profile(), store, store.Project(r.resolve(call, ".")))
}

// Starting snapshots affected project directories once a write tool or local command is cleared to run after any approval waits.
// Before local programs start, it also marks the working tree so Finished attributes only changes made during execution (not earlier
// edits or edits while waiting for approval). Concurrent writes during execution are attributed to the program, and restores always take
// a safety snapshot first. Refused or blocked calls never reach Starting. Total lock waiting is capped at checkpoints.LockWait.
func (r *registrant) Starting(ctx context.Context, call *tools.Call) {
	store := r.store(call)
	if store == nil {
		return
	}
	def, ok := r.tools.Def(call.Name)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkpoints.LockWait)
	defer cancel()
	if def.Shell != nil {
		if text, folder, runs := def.Shell(call); runs {
			r.running(ctx, call, def, store, text, folder)
			return
		}
	}
	if def.Paths == nil {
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
		r.take(ctx, call.SessionID, store, store.Project(r.resolve(call, path)), "before "+call.Name)
	}
}

// running snapshots and marks the target project right before a local program executes. text describes the command and folder is the
// target directory (empty defaults to the session directory).
func (r *registrant) running(ctx context.Context, call *tools.Call, def tools.Def, store *checkpoints.Store, text, folder string) {
	project := store.Project(r.resolve(call, cmp.Or(strings.TrimSpace(folder), ".")))
	// Primes the project index first so Mark reuses cached file stats instead of hashing every file twice.
	if !store.Primed(project) && r.take(ctx, call.SessionID, store, project, "Before a session's first change") == "" && ctx.Err() != nil {
		return
	}
	// Saves a rollback snapshot for non-shell runners or potentially destructive shell commands.
	// Always use a separate Mark as the diff baseline because pruning can drop snapshots while the program runs.
	if def.Runs != tools.RunsCommands || changes(text) {
		r.take(ctx, call.SessionID, store, project, "before "+call.Name+": "+strs.Line(text))
	}
	if baseline := store.Mark(ctx, project); baseline.Tree != "" {
		r.mu.Lock()
		r.commands[call] = command{dir: project, baseline: baseline}
		r.mu.Unlock()
	}
}

// Finished records files modified by write tools, and the files a program changed since its baseline. A call that never started has
// no baseline, so nothing is recorded for it.
func (r *registrant) Finished(call *tools.Call, result string) {
	store := r.store(call)
	r.mu.Lock()
	ran, shell := r.commands[call]
	// A command still running in the background, whether asked for, moved there at a timeout or when the user wrote, is recorded once it
	// ends. Its record is kept with the lock released, since keeping waits for the store, which another session's snapshot can hold for
	// as long as it stages. The command stays listed meanwhile, so an end that comes before the record exists marks it ended, and the
	// record is settled right after it is written.
	if shell && store != nil && !ran.ended && r.terminal.Jobs.Calling(call.SessionID, call.ToolCallID) {
		r.backgrounds[call.SessionID] = call.Env.Config
		r.mu.Unlock()
		store.Keep(ran.dir, ran.baseline, call.SessionID, call.ToolCallID)
		r.mu.Lock()
		ended := r.commands[call].ended
		delete(r.commands, call)
		r.mu.Unlock()
		if ended {
			store.Ended(call.SessionID, call.ToolCallID, func(other string) bool { return r.terminal.Jobs.Calling(other, call.ToolCallID) })
		}
		return
	}
	delete(r.commands, call)
	r.mu.Unlock()
	if store == nil {
		// Checkpoints were disabled or switched to an unsupported backend while the program ran, so discard the mark.
		if shell {
			checkpoints.Open(call.Env.Config).Discard(ran.baseline)
		}
		return
	}
	if shell {
		store.RecordSince(ran.dir, ran.baseline)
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
