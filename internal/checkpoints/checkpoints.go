// Package checkpoints manages project file snapshots in a shared bare git store per profile.
// Snapshots are taken before agent file edits or deletions and restored via /rollback while preserving user edits.
package checkpoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Checkpoint directory layout for a profile.
const (
	// Shared bare git repository.
	storeDir = "store"
	// Ref namespace for project snapshots.
	refPrefix = "refs/icebath"
	// Sibling directory storing pre-command file marks (trees and their unique objects) until changes are recorded,
	// and retention duration for abandoned marks and background command records.
	marksDir = "marks"
	markAge  = 24 * time.Hour
	// Per-project git index, metadata, and agent write ledger directories inside the store.
	indexDir   = "indexes"
	projectDir = "projects"
	ledgerDir  = "ledgers"
	// Per-project map inside the store from pre-prune checkpoint IDs to their replayed IDs.
	aliasDir = "aliases"
	// Prefix for archives of pre-existing entries moved during store initialization.
	legacyPrefix = "legacy-"
	// Timestamp marker for the last automatic cleanup.
	pruneMarker = ".last_prune"
	// Marker indicating pending garbage collection after a history rewrite.
	gcPending = ".gc-pending"
	// Maximum agent write entries retained per project ledger.
	ledgerMax = 2000
	// Maximum file count allowed in a snapshotted project.
	maxFiles = 50000
)

// Exclude patterns omitted from every snapshot.
var excludes = []string{
	"node_modules/", "dist/", "build/", "target/", "out/", ".next/", ".nuxt/",
	"__pycache__/", "*.pyc", "*.pyo", ".cache/", ".pytest_cache/", ".mypy_cache/", ".ruff_cache/", "coverage/", ".coverage",
	".venv/", "venv/", "env/",
	".git/", ".hg/", ".svn/",
	".worktrees/",
	"*.so", "*.dylib", "*.dll", "*.o", "*.a", "*.jar", "*.class", "*.exe", "*.obj",
	"*.mp4", "*.mov", "*.mkv", "*.webm", "*.zip", "*.tar", "*.tar.gz", "*.tgz", "*.7z", "*.rar", "*.iso",
	".env", ".env.*", ".env.local", ".env.*.local",
	".DS_Store", "Thumbs.db",
	"*.log",
}

// Files or directories that identify a project root.
var markers = []string{".git", "pyproject.toml", "package.json", "Cargo.toml", "go.mod", "Makefile", "pom.xml", ".hg", "Gemfile"}

// Store manages checkpoints and size limits for a single profile.
type Store struct {
	base      string
	enabled   bool
	snapshots int
	// Size limits in megabytes for the store and individual files (0 disables the limit).
	totalMB int
	fileMB  int
	// Maximum duration allowed for a single git command.
	timeout time.Duration
	// Raw env-var expressions from config for limit settings, preserved for user-facing messages.
	said map[string]string
	// Settings directory where cross-session restore records are stored.
	settings string
}

// Base returns the checkpoint directory path for the active profile in cfg.
func Base(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "checkpoints")
}

// Open initializes a Store using checkpoint settings from cfg.
func Open(cfg *config.Config) *Store {
	return &Store{
		base:      Base(cfg),
		enabled:   cfg.GetBool(checkpointsconfig.Enabled),
		snapshots: cfg.GetInt(checkpointsconfig.MaxSnapshots),
		totalMB:   cfg.GetInt(checkpointsconfig.MaxTotalSize),
		fileMB:    cfg.GetInt(checkpointsconfig.MaxFileSize),
		// Clamped between 10s and 60s by the config setting definition.
		timeout:  cfg.GetDuration(checkpointsconfig.GitTimeout),
		said:     referenced(cfg, checkpointsconfig.MaxTotalSize, checkpointsconfig.MaxFileSize, checkpointsconfig.GitTimeout),
		settings: cfg.Dir(),
	}
}

// referenced records config values using env-var interpolation so messages preserve the raw expression.
func referenced(cfg *config.Config, keys ...string) map[string]string {
	said := map[string]string{}
	for _, key := range keys {
		if text, ok := cfg.Written(key).(string); ok && config.Referencing(text) {
			said[key] = strings.TrimSpace(text)
		}
	}
	return said
}

// told returns the configured env-var expression for key if present, or fallback otherwise.
func (s *Store) told(key, words string) string {
	if written, ok := s.said[key]; ok {
		return written
	}
	return words
}

// Enabled reports whether checkpointing is enabled.
func (s *Store) Enabled() bool { return s.enabled }

func (s *Store) store() string { return filepath.Join(s.base, storeDir) }

// made reports whether the bare git store has been initialized.
func (s *Store) made() bool { return fsx.Exists(filepath.Join(s.store(), "HEAD")) }

// hash returns the truncated SHA-256 key for a project directory path.
func hash(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Written(dir)))
	return hex.EncodeToString(sum[:])[:16]
}

func ref(project string) string { return refPrefix + "/" + project }

func (s *Store) index(project string) string { return filepath.Join(s.store(), indexDir, project) }

// unlockIndex removes a stale git index lock left behind when git is killed mid-write (for example on timeout or cancellation).
// All index-touching git commands run under the store lock and git.Run waits for killed process groups to exit, so any lock file present
// under the store lock is guaranteed stale and would otherwise block future snapshots and restores.
func (s *Store) unlockIndex(project string) {
	path := s.index(project) + ".lock"
	if err := os.Remove(path); err == nil {
		log.Info().Str("index", s.index(project)).Msg("Removed stale git index lock")
	} else if !errors.Is(err, fs.ErrNotExist) {
		log.Warn().Err(err).Str("index", s.index(project)).Msg("Could not remove stale git index lock")
	}
}

// Primed reports whether the project's git index exists for incremental snapshots.
func (s *Store) Primed(workdir string) bool { return fsx.Exists(s.index(hash(workdir))) }

func (s *Store) meta(project string) string {
	return filepath.Join(s.store(), projectDir, project+".json")
}

func (s *Store) ledgerPath(project string) string {
	return filepath.Join(s.store(), ledgerDir, project+".json")
}

// home returns the cleaned user home directory path, or "" if unavailable.
func home() string {
	if dir, err := os.UserHomeDir(); err == nil && dir != "" {
		return filepath.Clean(dir)
	}
	return ""
}

// lockPath returns the store lock path outside the base directory so clearing base does not remove the lock.
func lockPath(base string) string {
	base = fsx.Resolved(base)
	return filepath.Join(filepath.Dir(base), "."+filepath.Base(base)+".lock")
}

// LockWait is the maximum time a checkpoint operation waits to acquire the store lock.
const LockWait = 30 * time.Second

// lock acquires the store lock, waiting up to LockWait or until ctx is canceled.
func lock(ctx context.Context, base string) (func(), error) {
	release, err := fsx.Lock(ctx, lockPath(base), LockWait)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, fmt.Errorf("Another session is using the checkpoints in %s. Try again in a moment.", base)
	}
	return release, err
}

// step configures a single git command invocation against the store.
type step struct {
	// Command timeout (0 uses the store default).
	timeout time.Duration
	// Project-specific git index file, or "" to use the store index.
	index string
	// Exit codes treated as expected rather than logged as errors.
	allowed []int
	env     map[string]string
	// Standard input bytes passed to git, or nil when empty.
	input []byte
}

// machine returns a clean environment without user or system git config.
func machine() map[string]string {
	env := proc.Machine()
	maps.Copy(env, map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"})
	return env
}

// environment builds a git environment targeting store, workdir, and an optional index file.
func environment(store, workdir, index string) map[string]string {
	env := machine()
	maps.Copy(env, map[string]string{"GIT_DIR": store, "GIT_WORK_TREE": workdir})
	if index != "" {
		env["GIT_INDEX_FILE"] = index
	}
	return env
}

// text normalizes git output line endings to \n.
func text(out string) string {
	return strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", "\n"), "\r", "\n")
}

// git runs a git command against the store using workdir as the work tree.
func (s *Store) git(workdir string, st step, args ...string) (bool, string, string) {
	return s.run(context.Background(), workdir, st, args...)
}

// run executes a git command against the store, stopping if ctx is canceled (for read-only steps), and reports whether it exited with 0.
func (s *Store) run(ctx context.Context, workdir string, st step, args ...string) (bool, string, string) {
	code, out, errs := s.exit(ctx, workdir, st, args...)
	return code == 0, out, errs
}

// exit runs a git command against the store and returns its exit code, or -1 if git could not run to completion
// (missing binary, launch failure, context cancellation, or timeout).
func (s *Store) exit(ctx context.Context, workdir string, st step, args ...string) (int, string, string) {
	wd := fsx.Written(workdir)
	shown := "git " + strings.Join(args, " ")
	if info, err := os.Stat(wd); err != nil || !info.IsDir() {
		reason := "working directory not found: " + wd
		if err == nil {
			reason = "working directory is not a directory: " + wd
		}
		log.Error().Str("reason", reason).Msg("Git command skipped: " + shown)
		return -1, "", reason
	}
	env := environment(s.store(), wd, st.index)
	if !git.Installed(env) {
		return -1, "", "git is not installed or not on your PATH"
	}
	maps.Copy(env, st.env)
	timeout := st.timeout
	if timeout <= 0 {
		timeout = s.timeout
	}
	result, err := git.Run(ctx, wd, env, timeout, st.input, args...)
	if ctx.Err() != nil {
		return -1, "", ctx.Err().Error()
	}
	if timed, ok := errors.AsType[*git.TimeoutError](err); ok {
		reason := fmt.Sprintf("`%s` took longer than %s", shown, strs.Span(timed.Timeout))
		log.Error().Msg(reason)
		return -1, "", reason
	}
	if err != nil {
		log.Error().Err(err).Msg("Unexpected git error running " + shown)
		return -1, "", err.Error()
	}
	out, errs := result.Stdout, strings.TrimSpace(text(result.Stderr))
	if !slices.Contains(args, "-z") {
		out = strings.TrimSpace(text(out))
	}
	if result.Code != 0 && !slices.Contains(st.allowed, result.Code) {
		log.Error().Int("code", result.Code).Str("stderr", errs).Msg("Git command failed: " + shown)
	}
	return result.Code, out, errs
}

// out runs a git command and returns stdout on success, or "" on failure.
func (s *Store) out(workdir string, st step, args ...string) string {
	ok, out, _ := s.git(workdir, st, args...)
	if !ok {
		return ""
	}
	return out
}

// tip returns the latest commit SHA for ref name, or "" if none exists.
func (s *Store) tip(workdir, name string) string {
	return s.out(workdir, step{allowed: []int{128}}, "rev-parse", "--verify", name+"^{commit}")
}

// init initializes the bare git store once, archiving any pre-existing files in the base directory.
func (s *Store) init() (string, error) {
	store := s.store()
	if !fsx.Exists(store) {
		if err := os.MkdirAll(s.base, 0o700); err != nil {
			return "Could not create checkpoint directory: " + err.Error(), nil
		}
		if err := s.archiveStrays(); err != nil {
			return "", err
		}
	}
	if s.made() {
		return "", nil
	}
	for _, dir := range []string{store, filepath.Join(store, indexDir), filepath.Join(store, projectDir)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	}
	env := machine()
	if !git.Installed(env) {
		return "Checkpoints require git, which is not installed or not on your PATH.", nil
	}
	result, err := git.Run(context.Background(), s.base, env, s.timeout, nil, "init", "--bare", store)
	if _, ok := errors.AsType[*git.TimeoutError](err); ok {
		return fmt.Sprintf("Could not initialize checkpoints: `git init --bare %s` took longer than %s.", store,
			s.told(checkpointsconfig.GitTimeout, strs.Span(s.timeout))), nil
	}
	if err != nil {
		return "Could not initialize checkpoints: " + err.Error(), nil
	}
	if result.Code != 0 {
		return "Could not initialize checkpoints: " + strings.TrimSpace(text(result.Stderr)), nil
	}
	for _, setting := range [][2]string{{"user.email", "icebath@local"}, {"user.name", "icebath checkpoint"}, {"commit.gpgsign", "false"},
		{"tag.gpgSign", "false"}, {"gc.auto", "0"}} {
		s.git(s.base, step{}, "config", setting[0], setting[1])
	}
	if err := os.MkdirAll(filepath.Join(store, "info"), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(store, "info", "exclude"), []byte(strings.Join(excludes, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Debug().Msg("Initialised checkpoint store at " + store)
	return "", nil
}

// archiveStrays moves unexpected entries in the base directory into a timestamped archive. Orphaned marks from a removed store are
// deleted instead because their trees reference missing objects in that store.
func (s *Store) archiveStrays() error {
	entries, err := os.ReadDir(s.base)
	if err != nil {
		return err
	}
	archive := ""
	for _, entry := range entries {
		name := entry.Name()
		if name == storeDir || name == pruneMarker || strings.HasPrefix(name, legacyPrefix) {
			continue
		}
		if name == marksDir {
			if err := removeTree(filepath.Join(s.base, name)); err != nil {
				log.Warn().Err(err).Msg("Could not remove stale checkpoint marks")
			}
			continue
		}
		if archive == "" {
			archive = filepath.Join(s.base, legacyPrefix+time.Now().Format("20060102-150405"))
			if err := os.MkdirAll(archive, 0o700); err != nil {
				log.Warn().Err(err).Msg("Could not create archive directory")
				return nil
			}
		}
		if err := os.Rename(filepath.Join(s.base, name), filepath.Join(archive, name)); err != nil {
			log.Warn().Err(err).Msg("Could not archive " + filepath.Join(s.base, name))
		}
	}
	if archive != "" {
		log.Info().Msg("Archived existing checkpoint files to " + archive + ". Clear them in /checkpoints when not needed.")
	}
	return nil
}

// project stores per-project checkpoint metadata.
type project struct {
	Workdir string  `json:"workdir"`
	Created float64 `json:"created_at"`
	Touched float64 `json:"last_touch"`
	// Parent directory device and inode to distinguish deleted directories from unmounted volumes.
	ParentDev uint64 `json:"workdir_parent_dev,omitempty"`
	ParentIno uint64 `json:"workdir_parent_ino,omitempty"`
	// Project hash key.
	Hash string `json:"-"`
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// touch updates project metadata and records parent directory identity while the directory exists.
func (s *Store) touch(workdir string) {
	wd := fsx.Written(workdir)
	path := s.meta(hash(wd))
	var meta project
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &meta)
	}
	meta.Workdir, meta.Touched = wd, now()
	if meta.Created == 0 {
		meta.Created = meta.Touched
	}
	if fsx.Exists(wd) {
		if dev, ino, err := identity(filepath.Dir(filepath.Clean(wd))); err == nil && dev != 0 && ino != 0 {
			meta.ParentDev, meta.ParentIno = dev, ino
		}
	}
	data, err := json.Marshal(meta)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("Could not write project metadata " + path)
	}
}

// projects loads metadata for all tracked projects in the store.
func (s *Store) projects() []project {
	dir := filepath.Join(s.store(), projectDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []project
	for _, entry := range entries {
		stem, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || stem == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var meta project
		if json.Unmarshal(data, &meta) != nil {
			continue
		}
		meta.Hash = stem
		out = append(out, meta)
	}
	return out
}

// write records the SHA-256 digest of an agent-written file ("" for deletions) and its timestamp.
type write struct {
	SHA256 string  `json:"sha256"`
	TS     float64 `json:"ts"`
}

// ledger returns the tracked agent writes for a project, keyed by file path.
func (s *Store) ledger(project string) map[string]write {
	ledger := map[string]write{}
	if data, err := os.ReadFile(s.ledgerPath(project)); err == nil {
		json.Unmarshal(data, &ledger)
	}
	return ledger
}

// keep writes the ledger, trimming older entries to ledgerMax.
func (s *Store) keep(project string, ledger map[string]write) {
	if len(ledger) > ledgerMax {
		paths := slices.SortedFunc(maps.Keys(ledger), func(a, b string) int {
			if ledger[a].TS != ledger[b].TS {
				if ledger[a].TS > ledger[b].TS {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		capped := make(map[string]write, ledgerMax)
		for _, path := range paths[:ledgerMax] {
			capped[path] = ledger[path]
		}
		ledger = capped
	}
	path := s.ledgerPath(project)
	data, err := json.Marshal(ledger)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("Failed to save agent-write ledger for " + project)
	}
}

// count counts directory entries up to maxFiles+1, stopping early once ctx ends, and returns the junctions and mount points among them.
func count(ctx context.Context, dir string) (int, []string) {
	return scan(ctx, dir, maxFiles)
}

// scan counts entries under dir up to bound+1 (or all entries when bound is 0), stopping early if ctx is canceled. Excluded folders
// like node_modules or .git count as a single entry and are not walked. Also returns relative slash-separated paths for Windows junctions
// and mount points, which Go reports as irregular and skips while git traverses them, so staging can exclude them.
func scan(ctx context.Context, dir string, bound int) (int, []string) {
	n := 0
	var junctions []string
	stop := errors.New("stop")
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return stop
		}
		if path == dir || err != nil && d == nil {
			return nil
		}
		if n++; bound > 0 && n > bound {
			return stop
		}
		if err != nil && d.IsDir() || d.IsDir() && excludedFolder(d.Name()) {
			return fs.SkipDir
		}
		if d.Type() == fs.ModeIrregular {
			rel, err := filepath.Rel(dir, path)
			// Skip junctions inside excluded directories such as node_modules.
			_, _, isJoint := fsx.Joint(path)
			if err == nil && (isJoint || fsx.IsDir(path)) &&
				!slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), excludedFolder) {
				junctions = append(junctions, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return n, junctions
}

// excludedFolder reports whether name matches a directory excluded from snapshots.
func excludedFolder(name string) bool {
	return slices.Contains(excludes, name+"/")
}

// linked returns all Windows junctions and mount points under dir. On non-Windows platforms git never traverses symlinks and mount
// points behave as ordinary directories, so it returns nil without walking.
func linked(ctx context.Context, dir string) []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	_, junctions := scan(ctx, dir, 0)
	return junctions
}

// fenced builds literal exclude pathspecs so git skips each junction and everything inside it.
func fenced(junctions []string) []string {
	specs := make([]string, 0, len(junctions))
	for _, rel := range junctions {
		specs = append(specs, ":(exclude,literal)"+rel)
	}
	return specs
}

// size computes total regular-file bytes under dir, following file symlinks without recursing into symlinked directories.
func size(dir string) int64 {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return 0
	}
	entries, _ := os.ReadDir(dir)
	var total int64
	for _, entry := range entries {
		total += below(filepath.Join(dir, entry.Name()), entry)
	}
	return total
}

// below sums regular-file bytes for entry and recurses into non-symlink directories.
func below(path string, entry fs.DirEntry) int64 {
	var total int64
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		total = info.Size()
	}
	if !entry.IsDir() {
		return total
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return total
	}
	for _, inner := range entries {
		total += below(filepath.Join(path, inner.Name()), inner)
	}
	return total
}

// tally computes total size under dir and separate sizes for immediate entries matching pick.
func tally(dir string, entries []fs.DirEntry, pick func(name string) bool) (int64, map[string]int64) {
	info, err := os.Lstat(dir)
	walked := err == nil && info.IsDir()
	var total int64
	parts := map[string]int64{}
	for _, entry := range entries {
		name, path := entry.Name(), filepath.Join(dir, entry.Name())
		switch {
		case pick(name) && entry.IsDir():
			inner, err := os.ReadDir(path)
			var held int64
			for _, kid := range inner {
				held += below(filepath.Join(path, kid.Name()), kid)
			}
			parts[name] = held
			if walked && err == nil {
				total += held
			}
			continue
		case pick(name):
			parts[name] = 0
		}
		if walked {
			total += below(path, entry)
		}
	}
	return total, parts
}

// outside returns git pathspec exclusions for the checkpoint directory and its lock if inside workdir.
func (s *Store) outside(workdir string) []string {
	base, wd := fsx.Written(s.base), fsx.Written(workdir)
	rel, err := filepath.Rel(wd, base)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil
	}
	lock := filepath.Join(filepath.Dir(rel), "."+filepath.Base(rel)+".lock")
	return []string{"--", ":(exclude)" + filepath.ToSlash(rel), ":(exclude)" + filepath.ToSlash(lock)}
}

// removeTree recursively deletes a directory tree, retrying after chmod on permission errors, and refuses symlinks at the root.
func removeTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return &os.PathError{Op: "remove", Path: path, Err: errors.New("cannot remove directory through a symbolic link")}
	}
	return removeDir(path)
}

func removeDir(dir string) error {
	var names []string
	if err := retry(dir, func() error {
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer f.Close()
		names, err = f.Readdirnames(-1)
		return err
	}); err != nil {
		return err
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			if err := removeDir(path); err != nil {
				return err
			}
			continue
		}
		if err := retry(path, func() error { return os.Remove(path) }); err != nil {
			return err
		}
	}
	return retry(dir, func() error { return os.Remove(dir) })
}

// retry runs op and retries once after adding owner write and search permissions on permission errors, skipping symbolic links.
func retry(path string, op func() error) error {
	err := op()
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	for _, target := range []string{filepath.Dir(path), path} {
		if info, err := os.Lstat(target); err == nil && info.Mode()&fs.ModeSymlink == 0 {
			os.Chmod(target, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)|0o300)
		}
	}
	return op()
}

// NotEnabled is returned when checkpoints are disabled in settings.
const NotEnabled = "Checkpoints are off. Enable checkpoints in /settings under Tools › Checkpoints."

// Scope describes checkpoint availability for a session's working directory and terminal backend.
type Scope struct {
	*Store
	Directory string
	Refusal   string
	// Active profile name.
	Profile string
}

// For resolves the checkpoint Scope for a session in directory using host's terminal backend.
func For(cfg *config.Config, directory string, host *terminal.Terminal) *Scope {
	store := Open(cfg)
	scope := &Scope{Store: store, Directory: store.Project(directory), Profile: cfg.Profile()}
	if refusal := Hosted(cfg); refusal != "" {
		scope.Refusal = refusal
	} else if backend, err := host.Configured(cfg); err == nil {
		scope.Refusal = Refusal(backend)
	}
	return scope
}

// Hosted explains why checkpoints are disabled for a hosted profile, or returns "" for local profiles.
// Hosted profile files live in a remote sandbox rather than on the local machine.
func Hosted(cfg *config.Config) string {
	if _, hosted := terminal.Hosted(cfg); hosted {
		return "Checkpoints are disabled for a hosted profile because its files live in its sandbox, not on this machine."
	}
	return ""
}
