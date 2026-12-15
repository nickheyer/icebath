package terminal

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Maximum age for generated media synced to remote sandboxes.
const generatedRecent = 24 * time.Hour

// Case-folded directory and file names excluded when syncing skill directories into sandboxes.
var uncopied = map[string]bool{
	".git": true, ".github": true, ".hub": true, ".archive": true, ".curator_backups": true, ".locks": true, ".icebath-dist": true,
	".venv": true, "venv": true, "node_modules": true, "site-packages": true, "__pycache__": true, ".tox": true, ".nox": true,
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".restore-backups": true,
	// The versions of this computer that a sync-back kept when a file had changed on both sides, which stay here.
	conflictsFolder: true,
}

// Case-folded directory and file names automatically read by version control tools, editors, or shell hooks on directory entry.
// Because these files can trigger arbitrary command execution, they are never synced between host and sandbox.
var activated = map[string]bool{
	// Version control metadata with settings and hooks that can execute commands or be read by git shell prompts
	".git": true, ".hg": true, ".sl": true, ".jj": true, ".bzr": true, ".pijul": true, "_darcs": true, ".husky": true,
	// Editor workspace settings, tasks and run configurations, which name interpreters, tools and commands run when the folder is opened
	".vscode": true, ".idea": true, ".devcontainer": true, ".zed": true, ".fleet": true, ".exrc": true, ".nvimrc": true, ".nvim.lua": true,
	".lazy.lua": true,
	// Shell hooks and tool managers that load settings, environments and hooks on cd
	".envrc": true, ".direnv": true, "mise.toml": true, ".mise.toml": true, "mise.local.toml": true, ".mise.local.toml": true, ".mise": true,
	".rtx.toml": true, ".tool-versions": true, ".config": true,
}

// skipped reports whether name is excluded from upload and sync-back: activated names everywhere, and excluded skill subdirectories
// outside cache directories (which sync in full).
func skipped(name string, cached bool) bool {
	name = fsx.FoldAll(name)
	return activated[name] || !cached && uncopied[name]
}

// Names git reads inside a repository folder, case folded: those that make a folder one (HEAD with objects and refs, or a commondir or
// gitdir file that points at them) and those that hold its settings, hooks and state.
var gitDirNames = map[string]bool{"head": true, "objects": true, "refs": true, "commondir": true, "gitdir": true, "config": true,
	"config.worktree": true, "packed-refs": true, "hooks": true, "info": true, "logs": true, "index": true, "description": true,
	"worktrees": true, "modules": true, "reftable": true, "shallow": true, "branches": true, "fetch_head": true, "orig_head": true}

// repositoryShaped reports whether a folder holding the case-folded names is a git repository as git's discovery judges one. Git then
// takes the folder's config, which can name commands such as core.fsmonitor, whenever it runs there or in a folder below.
func repositoryShaped(names map[string]bool) bool {
	return names["head"] && names["objects"] && names["refs"] || names["commondir"] || names["gitdir"]
}

// shapedFolder reports whether the folder dir on this computer is repository-shaped. Its git metadata stays out of upload and sync-back,
// so a sandbox never reads or rewrites that config, while its other files still travel.
func shapedFolder(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	names := map[string]bool{}
	for _, entry := range entries {
		names[fsx.FoldAll(entry.Name())] = true
	}
	return repositoryShaped(names)
}

// sessions returns all session IDs associated with the environment.
func (s *Spec) sessions() []string {
	sessions := s.Terminal.Sessions(s.Key)
	if s.Session != "" && !slices.Contains(sessions, s.Session) {
		sessions = append(sessions, s.Session)
	}
	return sessions
}

// Skills collects skill directories, the folders of locked skills, credential files, and filtered environment variables required by the
// environment's sessions. File sync calls it on every pass, teardown included, so a lock set or cleared while a sandbox runs counts when
// its files come back.
func (s *Spec) Skills(skillset *skills.Registry) (Skills, map[string]string) {
	scope := skillset.Scope(s.Config, s.Folder)
	external, shown := scope.ExternalWritten()
	locked, err := scope.LockedRoots()
	if err != nil {
		log.Debug().Err(err).Msg("file_sync: could not read the skill lock record, keeping all local skill folders unchanged")
	}
	needs := Skills{Own: scope.Dir(), External: external, ShownExternal: shown, Project: scope.ProjectDirs(),
		Locked: slices.Sorted(maps.Keys(locked))}
	for _, session := range s.sessions() {
		_, files := skillset.Needs(s.Config, session)
		needs.Files = append(needs.Files, files...)
	}
	return needs, s.variables(skillset)
}

// variables returns merged skill environment variables with managed secrets excluded.
func (s *Spec) variables(skillset *skills.Registry) map[string]string {
	values := map[string]string{}
	for _, session := range s.sessions() {
		variables, _ := skillset.Needs(s.Config, session)
		maps.Copy(values, variables)
	}
	return s.Terminal.skillValues(s.Config, values)
}

// ChildEnv builds the host command environment using the session client's toolchain and skill-requested variables.
// Credentials the session's chat platform entitles it to pass credential filtering, since they are that platform's own.
func (s *Spec) ChildEnv(skillset *skills.Registry) map[string]string {
	extra := map[string]string{}
	for name, value := range s.Terminal.Entitled(s.Config, s.Terminal.seat(s.Config, s.Session)) {
		extra[forcePrefix+name] = value
	}
	return s.Terminal.childEnv(s.Config, s.Terminal.Client(s.Config, s.Session).Toolchain(s.Config.Environ()), extra, s.variables(skillset))
}

// SyncFiles enumerates local files to sync under base in a remote sandbox, skipping excluded skill subdirs and stale generated media. It
// also emits the rules sync-back follows: the profile skills folder and the cache folders take new files from the sandbox, while every
// locked skill folder and the skills records are never written from it.
func SyncFiles(cfg *config.Config, base string, needs Skills) []SyncFile {
	base = strings.TrimRight(base, "/")
	files, folders := Handed(cfg, base, needs)
	var out []SyncFile
	for _, f := range files {
		out = append(out, SyncFile{Host: f.Host, Remote: f.Sandbox, UploadOnly: true})
	}
	for _, root := range needs.Locked {
		out = append(out, SyncFile{Host: root, Locked: true, DirOnly: true})
	}
	cutoff := time.Now().Add(-generatedRecent)
	for _, folder := range folders {
		relFolder := strings.TrimPrefix(folder.Sandbox, base+"/")
		cached := slices.Contains(CacheDirs, relFolder)
		own := relFolder == "skills"
		root := fsx.Resolved(folder.Host)
		if own {
			for _, name := range skills.Records() {
				out = append(out, SyncFile{Host: filepath.Join(root, name), Remote: folder.Sandbox + "/" + name, Locked: true, DirOnly: true})
			}
		}
		// Only the profile's own skills folder and the cache folders belong to icebath, so only they take new files from the sandbox.
		allowNew := own || cached
		if allowNew {
			out = append(out, SyncFile{Host: root, Remote: folder.Sandbox, AllowNewInDir: true, HostDir: root,
				RemoteDir: folder.Sandbox, DirOnly: true, Cache: cached})
		}
		shaped := map[string]bool{}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			// Also skip files matching excluded folder names (a .git file can redirect git to sandbox-written config) and git metadata
			// inside repository-shaped folders.
			if p != root && (skipped(d.Name(), cached) || shaped[filepath.Dir(p)] && gitDirNames[fsx.FoldAll(d.Name())]) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if shapedFolder(p) {
					shaped[p] = true
					log.Warn().Str("folder", p).Msg("file_sync: skipped git metadata for a local folder that is a git repository")
				}
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() || relFolder == "cache/generated" && info.ModTime().Before(cutoff) {
				return nil
			}
			if rel, err := filepath.Rel(root, p); err == nil {
				out = append(out, SyncFile{Host: p, Remote: folder.Sandbox + "/" + filepath.ToSlash(rel),
					AllowNewInDir: allowNew, HostDir: root, RemoteDir: folder.Sandbox, Cache: cached})
			}
			return nil
		})
	}
	return out
}

// Syncer is implemented by environments that sync profile files into a sandbox.
type Syncer interface {
	// SyncFiles immediately pushes modified host files into the sandbox.
	SyncFiles()
}

// push invokes SyncFiles on all cached environments for cfg's profile.
func (t *Terminal) push(cfg *config.Config) {
	t.mu.Lock()
	var syncers []Syncer
	for _, k := range t.kept {
		if syncer, ok := k.env.(Syncer); ok && k.config.Profile() == cfg.Profile() {
			syncers = append(syncers, syncer)
		}
	}
	t.mu.Unlock()
	for _, syncer := range syncers {
		syncer.SyncFiles()
	}
}
