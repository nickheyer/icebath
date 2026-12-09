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

	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Process holding the database or one of its logs open, the files it holds as target; or, unsure, what the scan could not inspect, which may
// hold them, target then saying why it could not, its pid 0 when it names no process
type holder struct {
	pid    int
	target string
	unsure bool
}

// Other processes holding the database, its write-ahead log, its shared memory or its journal open, on every system sqlitex.Foreign scans.
// Fails closed: whatever can't be inspected counts. A process whose open files can't be read counts when mayHold finds that it may hold
// this database
func foreignHolders(path string) []holder {
	found := sqlitex.Foreign(path, mayHold(path))
	out := make([]holder, len(found))
	for i, h := range found {
		out[i] = holder{pid: h.PID, target: h.Target, unsure: h.Unsure}
	}
	return out
}

// liveWriter reports whether a process other than the caller may be writing the database at path, so a repair, a vacuum or a checkpoint
// has no proof that it has the file alone: any holder the scan finds, unsure ones included, and otherwise a probe that asks for the file
// alone and finds it busy. The caller closes the store's own connections first, as the probe counts them too
func liveWriter(ctx context.Context, path string) bool {
	return sqlitex.LiveWriter(ctx, path, mayHold(path))
}

// mayHold returns the judgement the scan makes of a process whose open files it could not read: whether that process may have the
// database at path open. The scope it judges by is read once, at the first process it judges
func mayHold(path string) func(pid int) bool {
	var once sync.Once
	var scope holdScope
	return func(pid int) bool {
		once.Do(func() { scope = heldScope(path) })
		return scope.holds(heldEvidence{pid: pid, argv: sqlitex.Argv(pid), env: sqlitex.Environ(pid), dir: sqlitex.WorkDir(pid)})
	}
}

// holdScope is what decides whether a process whose open files can't be read may hold a store's database
type holdScope struct {
	// settings is the settings folder of the store with the database, absolute with its links followed, empty when it is not known.
	// database is the database file, absolute with its links followed
	settings, database string
	// family is the database and the files SQLite keeps beside it, each absolute with its links followed
	family []string
	// live has the ids of the live processes in the settings folder's process records, and listed reports whether those records could be
	// read at all
	live   map[int]bool
	listed bool
}

// heldScope reads what decides whether a process may hold the database at path: the settings folder of the store with that file, the
// database and the files beside it, and the live processes the folder's process records list. The settings folder is that of a store of
// this process with the file, otherwise the database's own folder when it keeps process records, where the default database lies. Every
// icebath process that runs sessions in a folder joins its records before it opens a store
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

// storeFolder returns the settings folder of a store of this process that opened the database, the file absolute with its links followed,
// empty when no store of this process opened it. It takes no lock of a store, so a caller holding one can scan
func storeFolder(database string) string {
	for other, at := range heldList() {
		if at == database {
			return other.config.Dir()
		}
	}
	return ""
}

// heldEvidence is what the scan could read of a process whose open files it could not read: its id, its command line and its
// environment, each nil when it can't be read, and its working folder, empty when it can't be read
type heldEvidence struct {
	pid  int
	argv []string
	env  map[string]string
	dir  string
}

// holds decides whether the process may have the store's database open, from the strongest evidence there is, in this order:
//   - a live process of the store's settings folder may hold it;
//   - a process whose command line can't be read, or that runs no icebath program, holds no icebath database;
//   - a command line that names the database or a file beside it holds it;
//   - the settings folder the process's own environment selects decides, through ICEBATH_HOME and the default folder, when the store's
//     folder is known;
//   - a command line that names a path in the settings folder or beside the database holds it;
//   - an icebath process missing from the folder's process records runs sessions in another folder, and with no records to read there is
//     no proof of that, so it may hold the database.
//
// That is upstream's order of evidence for a holder scoped to another home, on what icebath has in place of its home flags: one settings
// folder per process, chosen by the environment, and the process records of every folder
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

// commandLine returns the process's whole command line, its arguments joined by spaces, on every system sqlitex.Argv reads one on, or
// the words an unknown command when the system does not give it
func commandLine(pid int) string {
	argv := sqlitex.Argv(pid)
	if len(argv) == 0 {
		return "an unknown command"
	}
	return strings.TrimSpace(strings.Join(argv, " "))
}

// icebathProgram reports whether the command line runs an icebath program: one whose base name starts with icebath, without regard to case
// or a .exe ending, or the program this process runs
func icebathProgram(argv []string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe")
	return strings.HasPrefix(name, "icebath") || sqlitex.SameProgram(argv)
}

// heldPaths returns the absolute paths a command line names, each with its links followed: every argument that is an absolute path, and
// the value of every option written as -name=value whose value is one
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

// heldSettings returns the settings folder the process's environment selects, absolute with its links followed: the folder ICEBATH_HOME
// names, otherwise the default folder in the user's config folder, worked out as the process itself works it out. False when the
// environment can't be read or names no folder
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

// heldEnv returns the value of the variable in an environment, its name compared without regard to case on Windows, as Windows compares
// it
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

// heldConfig returns the user's config folder as the system names it to a process with the environment, the way os.UserConfigDir names
// it to this process: %AppData% on Windows, Library/Application Support in the home folder on macOS, and $XDG_CONFIG_HOME when it is
// absolute, otherwise .config in the home folder, elsewhere. Empty when the environment names none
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

// heldStores keeps every store of this process that has opened a database, so the holder scan knows the settings folder of a database
// and a store can tell which others have the same file open: the in-process half of the scan, which the scan of other processes can't
// see. A store stays listed until it is collected, and its own state says whether it has a file open at the time of asking
var heldStores = struct {
	sync.Mutex
	all map[weak.Pointer[store]]string
}{all: map[weak.Pointer[store]]string{}}

// holding lists the store among the stores of this process, with the database file at path it opened. The store calls it each time it
// opens a database, while it holds its mu
func (s *store) holding(path string) {
	resolved := fsx.Resolved(path)
	heldStores.Lock()
	defer heldStores.Unlock()
	heldStores.all[weak.Make(s)] = resolved
}

// heldList returns the stores of this process that heldStores keeps, each with the database file it opened last, absolute with its links
// followed, and forgets the stores collected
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

// inProcessHolders returns the other stores of this process that have the database at path open and live. A vacuum and the checkpoint
// after it retire the generation of the file such a store still holds, so a vacuum counts them as it counts other processes. A store
// whose file was found replaced or damaged writes nothing more and is not counted: counting it would stop every later vacuum of the path
// for the rest of the process. The caller holds neither its own mu nor that of another store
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
			out = append(out, holder{pid: os.Getpid(), target: fmt.Sprintf("another session store of this process has %s open", path)})
		}
	}
	return out
}

// Processes holding write locks on the database or a file beside it, named by what each lock is, for the log when a write gives up.
// Where the system keeps no table of file locks, the processes that have those files open, or a line saying that none has
func lockHolders(path string) []string {
	if lines, ok := sqlitex.WriteLocks(path); ok {
		return lines
	}
	var out []string
	for _, h := range sqlitex.Foreign(path, nil) {
		if h.Unsure {
			out = append(out, "the files other processes have open can't all be read, because "+h.Target)
			continue
		}
		out = append(out, fmt.Sprintf("%s has %s open", sqlitex.Describe(h.PID), h.Target))
	}
	if len(out) == 0 {
		return []string{"this system names no holder of a file lock, and no other process has the database open"}
	}
	return out
}

func describeHolders(lines []string) string {
	if len(lines) == 0 {
		return "no write-class lock held at the deadline (the holder released just before it)"
	}
	return strings.Join(lines, " | ")
}

// Refusal of a task that would lose what another process holding the file has yet to write back. A process the scan found holding it is
// a fault.ErrContention refusal that nothing goes past. What the scan could not inspect is a *sessions.HeldError that the task's force
// goes past. nil when nothing holds it
func exclusive(task, path string, force bool) error {
	holders := foreignHolders(path)
	if slices.ContainsFunc(holders, func(h holder) bool { return !h.unsure && h.pid > 0 }) {
		return &fault.StoreError{Kind: fault.ErrContention, Text: refusal(task, path, holders, false)}
	}
	if refused := refusal(task, path, holders, force); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	return nil
}

// Refusal of a task that rewrites the store while other processes hold it, the task named as it starts a sentence, such as Freeing space;
// empty when none do, or when the task is forced to go on past them at the risk the refusal tells. Each process found comes once with the
// files it has open, and each thing the scan could not inspect once with why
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
	lines := []string{fmt.Sprintf("%s did not start, because another process is using %s.", task, path)}
	for _, pid := range slices.Sorted(maps.Keys(held)) {
		names := held[pid]
		slices.Sort(names)
		lines = append(lines, fmt.Sprintf("  %s has %s open.", sqlitex.Describe(pid), strings.Join(names, ", ")))
	}
	for _, why := range unsure {
		lines = append(lines, "  icebath can't prove that nothing else uses the database, because "+strs.Sentence(why))
	}
	return strings.Join(append(lines,
		"Changing the database while another process writes to it can stop every agent from replying. Nothing was lost.",
		"Quit the other icebath terminals and servers first, then try again."), "\n")
}
