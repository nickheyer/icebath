package sessions

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// holder describes a process holding the database or its sidecars open, or an uninspectable scan target when unsure is true.
type holder struct {
	pid    int
	target string
	unsure bool
}

// foreignHolders returns other processes with the database or its sidecars open, failing closed for uninspectable processes that may have it open.
func foreignHolders(path string) []holder {
	found := sqlitex.Foreign(path, mayHold(path))
	out := make([]holder, len(found))
	for i, h := range found {
		out[i] = holder{pid: h.PID, target: h.Target, unsure: h.Unsure}
	}
	return out
}

// liveWriter reports whether another process may be writing path (any foreign holder, or an exclusive lock probe failing as busy).
func liveWriter(ctx context.Context, path string) bool {
	return sqlitex.LiveWriter(ctx, path, mayHold(path))
}

// mayHold returns a predicate that evaluates whether an uninspectable PID may have path open, caching the scope on first call.
func mayHold(path string) func(pid int) bool {
	var once sync.Once
	var scope holdScope
	return func(pid int) bool {
		once.Do(func() { scope = heldScope(path) })
		return scope.holds(heldEvidence{pid: pid, argv: sqlitex.Argv(pid), env: sqlitex.Environ(pid), dir: sqlitex.WorkDir(pid)})
	}
}

// holdScope captures the store settings directory, database sidecar paths, and live registered PIDs used to judge uninspectable processes.
type holdScope struct {
	// settings is the resolved settings directory for the store owning database, or empty if unknown.
	settings, database string
	// family lists the resolved database and SQLite sidecar file paths.
	family []string
	// live tracks PIDs registered in the settings directory's process registry. listed indicates whether the registry was readable.
	live   map[int]bool
	listed bool
}

// heldScope builds the holdScope for path from any open store's config directory or sibling process registry.
func heldScope(path string) holdScope {
	database := fsx.Resolved(path)
	scope := holdScope{database: database, live: map[int]bool{}}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		scope.family = append(scope.family, database+suffix)
	}
	dir := storeFolder(database)
	if dir == "" && fsx.IsDir(running.Folder(filepath.Dir(database))) {
		dir = filepath.Dir(database)
	}
	if dir == "" {
		return scope
	}
	scope.settings = fsx.Resolved(dir)
	if _, err := os.ReadDir(running.Folder(dir)); err == nil {
		scope.listed = true
		for _, key := range running.Keys(dir) {
			if pid := keyPID(key); pid > 0 {
				scope.live[pid] = true
			}
		}
	}
	return scope
}

// storeFolder returns the config directory for any open in-process store for resolved database, without acquiring store locks.
func storeFolder(database string) string {
	for other, at := range heldList() {
		if at == database {
			return other.config.Dir()
		}
	}
	return ""
}

// heldEvidence stores inspectable process metadata (argv, environment, working directory) for an uninspectable-FD process.
type heldEvidence struct {
	pid  int
	argv []string
	env  map[string]string
	dir  string
}

// holds reports whether an uninspectable process may have the database open using process records, argv paths, and ICEBATH_HOME.
func (h holdScope) holds(e heldEvidence) bool {
	if h.live[e.pid] {
		return true
	}
	if len(e.argv) == 0 || !icebathProgram(e.argv) {
		return false
	}
	tokens := heldPaths(e.argv)
	for _, token := range tokens {
		if slices.Contains(h.family, token) {
			return true
		}
	}
	if root, ok := heldSettings(e); ok && h.settings != "" {
		return root == h.settings
	}
	for _, token := range tokens {
		if h.settings != "" && fsx.Within(token, h.settings) || fsx.Within(token, filepath.Dir(h.database)) {
			return true
		}
	}
	return !h.listed
}

// commandLine returns the space-joined command line for pid, or "unknown command" if unavailable.
func commandLine(pid int) string {
	argv := sqlitex.Argv(pid)
	if len(argv) == 0 {
		return "unknown command"
	}
	return strings.TrimSpace(strings.Join(argv, " "))
}

// icebathProgram reports whether argv invokes an icebath binary or matches the current executable.
func icebathProgram(argv []string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe")
	return strings.HasPrefix(name, "icebath") || sqlitex.SameProgram(argv)
}

// heldPaths extracts and resolves all absolute paths appearing in argv (directly or as -flag=path values).
func heldPaths(argv []string) []string {
	var out []string
	for _, token := range argv {
		if token == "" {
			continue
		}
		if _, value, ok := strings.Cut(token, "="); ok && strings.HasPrefix(token, "-") {
			token = value
		}
		if filepath.IsAbs(token) {
			out = append(out, fsx.Resolved(filepath.Clean(token)))
		}
	}
	return out
}

// heldSettings resolves the config directory from the target process's environment (ICEBATH_HOME or platform default).
func heldSettings(e heldEvidence) (string, bool) {
	if e.env == nil {
		return "", false
	}
	getenv := func(name string) string { return heldEnv(e.env, name) }
	user := getenv("HOME")
	if runtime.GOOS == "windows" {
		user = getenv("USERPROFILE")
	}
	found, err := home.Resolve(home.Facts{Getenv: getenv, User: user, Config: heldConfig(getenv), Cwd: e.dir,
		Windows: runtime.GOOS == "windows"})
	if err != nil || found.Root == "" {
		return "", false
	}
	return fsx.Resolved(found.Root), true
}

// heldEnv looks up name in env, matching case-insensitively on Windows.
func heldEnv(env map[string]string, name string) string {
	if value, ok := env[name]; ok || runtime.GOOS != "windows" {
		return value
	}
	for key, value := range env {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// heldConfig returns the user config directory derived from the target process's environment (matching os.UserConfigDir).
func heldConfig(getenv func(string) string) string {
	switch runtime.GOOS {
	case "windows":
		return getenv("AppData")
	case "darwin", "ios":
		if user := getenv("HOME"); user != "" {
			return user + "/Library/Application Support"
		}
		return ""
	}
	if dir := getenv("XDG_CONFIG_HOME"); dir != "" {
		if filepath.IsAbs(dir) {
			return dir
		}
		return ""
	}
	if user := getenv("HOME"); user != "" {
		return user + "/.config"
	}
	return ""
}

// heldStores tracks open in-process stores by weak pointer so process-holder checks can locate config directories and detect concurrent handles.
// The map is made by the first registration.
var heldStores struct {
	sync.Mutex
	all map[weak.Pointer[store]]string
}

// holding registers this store as using resolved path. Caller must own mu.
func (s *store) holding(path string) {
	resolved := fsx.Resolved(path)
	heldStores.Lock()
	defer heldStores.Unlock()
	if heldStores.all == nil {
		heldStores.all = map[weak.Pointer[store]]string{}
	}
	heldStores.all[weak.Make(s)] = resolved
}

// heldList returns live in-process stores mapped to their last opened resolved path, pruning garbage-collected entries.
func heldList() map[*store]string {
	heldStores.Lock()
	defer heldStores.Unlock()
	out := map[*store]string{}
	for pointer, at := range heldStores.all {
		if listed := pointer.Value(); listed != nil {
			out[listed] = at
		} else {
			delete(heldStores.all, pointer)
		}
	}
	return out
}

// inProcessHolders returns other active, non-halted stores in this process with path open. Caller must not lock any store mutex.
func (s *store) inProcessHolders(path string) []holder {
	resolved := fsx.Resolved(path)
	var out []holder
	for other, at := range heldList() {
		if other == s || at != resolved {
			continue
		}
		other.mu.Lock()
		live := other.db != nil && other.halted == nil && fsx.Resolved(other.path) == resolved
		other.mu.Unlock()
		if live {
			out = append(out, holder{pid: os.Getpid(), target: fmt.Sprintf("another session store in this process has %s open", path)})
		}
	}
	return out
}

// lockHolders describes processes holding write locks on path or its sidecars, falling back to open-file descriptors if lock tables are unavailable.
func lockHolders(path string) []string {
	if lines, ok := sqlitex.WriteLocks(path); ok {
		return lines
	}
	var out []string
	for _, h := range sqlitex.Foreign(path, nil) {
		if h.Unsure {
			out = append(out, "open files in other processes could not all be inspected: "+h.Target)
			continue
		}
		out = append(out, fmt.Sprintf("%s has %s open", sqlitex.Describe(h.PID), h.Target))
	}
	if len(out) == 0 {
		return []string{"file locks are not listed on this platform, and no other process has the database open"}
	}
	return out
}

func describeHolders(lines []string) string {
	if len(lines) == 0 {
		return "no write-class lock active at deadline (the holder released just before it)"
	}
	return strings.Join(lines, " | ")
}

// exclusive checks for other processes with path open, returning fault.ErrContention for confirmed holders or *sessions.HeldError
// for uninspectable targets unless force is true.
func exclusive(task, path string, force bool) error {
	holders := foreignHolders(path)
	if slices.ContainsFunc(holders, func(h holder) bool { return !h.unsure && h.pid > 0 }) {
		return fault.Contention(refusal(task, path, holders, false), nil)
	}
	if refused := refusal(task, path, holders, force); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	return nil
}

// refusal formats a multi-line error message listing processes or uninspectable conditions blocking task on path.
func refusal(task, path string, holders []holder, force bool) string {
	if force || len(holders) == 0 {
		return ""
	}
	held := map[int][]string{}
	var unsure []string
	for _, h := range holders {
		if h.unsure || h.pid <= 0 {
			if !slices.Contains(unsure, h.target) {
				unsure = append(unsure, h.target)
			}
			continue
		}
		if name := filepath.Base(strings.TrimSuffix(h.target, " (deleted)")); !slices.Contains(held[h.pid], name) {
			held[h.pid] = append(held[h.pid], name)
		}
	}
	lines := []string{fmt.Sprintf("%s did not start because another process is using %s.", task, path)}
	for _, pid := range slices.Sorted(maps.Keys(held)) {
		names := held[pid]
		slices.Sort(names)
		lines = append(lines, fmt.Sprintf("  %s has %s open.", sqlitex.Describe(pid), strings.Join(names, ", ")))
	}
	for _, why := range unsure {
		lines = append(lines, "  icebath cannot prove no other process is using the database: "+strs.Sentence(why))
	}
	return strings.Join(append(lines,
		"Modifying the database while another process writes to it can prevent agents from replying. Nothing was lost.",
		"Stop the other icebath servers and the programs that embed one first, then try again."), "\n")
}
