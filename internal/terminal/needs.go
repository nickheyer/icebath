package terminal

import (
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Maximum age for generated media synced to remote sandboxes.
const generatedRecent = 24 * time.Hour

// Directories excluded when copying skill directories into sandboxes.
var uncopied = map[string]bool{
	".git": true, ".github": true, ".hub": true, ".archive": true, ".curator_backups": true, ".locks": true, ".icebath-dist": true,
	".venv": true, "venv": true, "node_modules": true, "site-packages": true, "__pycache__": true, ".tox": true, ".nox": true,
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".restore-backups": true,
}

// sessions returns all session IDs associated with the environment.
func (s *Spec) sessions() []string {
	sessions := s.Terminal.Sessions(s.Key)
	if s.Session != "" && !slices.Contains(sessions, s.Session) {
		sessions = append(sessions, s.Session)
	}
	return sessions
}

// Skills collects skill directories, credential files, and filtered environment variables required by the environment's sessions.
func (s *Spec) Skills(skillset *skills.Registry) (Skills, map[string]string) {
	scope := skillset.Scope(s.Config, s.Folder)
	external, shown := scope.ExternalWritten()
	needs := Skills{Own: scope.Dir(), External: external, ShownExternal: shown, Project: scope.ProjectDirs()}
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

// SyncFiles enumerates local files to sync under base in a remote sandbox, skipping excluded skill subdirs and stale generated media.
func SyncFiles(cfg *config.Config, base string, needs Skills) []SyncFile {
	base = strings.TrimRight(base, "/")
	files, folders := Handed(cfg, base, needs)
	var out []SyncFile
	for _, f := range files {
		out = append(out, SyncFile{Host: f.Host, Remote: f.Sandbox, UploadOnly: true})
	}
	cutoff := time.Now().Add(-generatedRecent)
	for _, folder := range folders {
		relFolder := strings.TrimPrefix(folder.Sandbox, base+"/")
		cached := slices.Contains(CacheDirs, relFolder)
		allowNew := relFolder == "skills" || strings.HasPrefix(relFolder, "skills/") ||
			relFolder == "memories" || strings.HasPrefix(relFolder, "memories/")
		root := fsx.Resolved(folder.Host)
		if allowNew && root != "" {
			out = append(out, SyncFile{Host: root, Remote: folder.Sandbox, AllowNewInDir: true, HostDir: root,
				RemoteDir: folder.Sandbox, DirOnly: true})
		}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if !cached && p != root && uncopied[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() || relFolder == "cache/generated" && info.ModTime().Before(cutoff) {
				return nil
			}
			if rel, err := filepath.Rel(root, p); err == nil {
				out = append(out, SyncFile{Host: p, Remote: folder.Sandbox + "/" + filepath.ToSlash(rel),
					AllowNewInDir: allowNew, HostDir: root, RemoteDir: folder.Sandbox})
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
