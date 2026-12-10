package checkpoints

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Take creates a project snapshot unless workdir is root/home, exceeds maxFiles, or has no changes. Failures are logged and return "".
func (s *Store) Take(workdir, reason string) string {
	if !s.enabled {
		return ""
	}
	wd := fsx.Written(workdir)
	if wd == filepath.Dir(wd) || wd == home() {
		log.Debug().Str("directory", wd).Msg("Checkpoint skipped: directory too broad")
		return ""
	}
	release, err := lock(s.base)
	if err != nil {
		log.Debug().Err(err).Msg("Checkpoint failed (non-fatal)")
		return ""
	}
	defer release()
	sha, err := s.take(wd, reason, true)
	if err != nil {
		log.Debug().Err(err).Msg("Checkpoint failed (non-fatal)")
		return ""
	}
	return sha
}

// take creates a snapshot under the store lock, returning the new or existing tip commit SHA.
func (s *Store) take(wd, reason string, prune bool) (string, error) {
	failure, err := s.init()
	if err != nil {
		return "", err
	}
	if failure != "" {
		log.Debug().Msg("Checkpoint store init failed: " + failure)
		return "", nil
	}
	s.touch(wd)
	if count(wd) > maxFiles {
		log.Debug().Msgf("Checkpoint skipped: >%d files in %s", maxFiles, wd)
		return "", nil
	}
	project := hash(wd)
	index, name := s.index(project), ref(project)
	if fsx.Exists(index) {
		if tip := s.tip(wd, name); tip != "" {
			s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", tip)
		} else {
			os.Remove(index)
		}
	} else if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
		return "", err
	}
	if ok, _, errs := s.git(wd, step{timeout: s.timeout * 2, index: index}, append([]string{"add", "-A"}, s.outside(wd)...)...); !ok {
		log.Debug().Msg("Checkpoint git-add failed: " + errs)
		return "", nil
	}
	s.dropOversize(wd, index)
	tip := s.tip(wd, name)
	if tip != "" {
		if same, _, _ := s.git(wd, step{index: index, allowed: []int{1}}, "diff-index", "--cached", "--quiet", tip); same {
			log.Debug().Msg("Checkpoint skipped: no changes in " + wd)
			return tip, nil
		}
	} else if ok, listed, _ := s.git(wd, step{index: index}, "ls-files", "--cached"); ok && strings.TrimSpace(listed) == "" {
		log.Debug().Msg("Checkpoint skipped: empty tree in " + wd)
		return "", nil
	}
	ok, tree, errs := s.git(wd, step{index: index}, "write-tree")
	if !ok || tree == "" {
		log.Debug().Msg("Checkpoint write-tree failed: " + errs)
		return "", nil
	}
	if ok, listing, _ := s.git(wd, step{}, "ls-tree", "-r", "-z", tree); ok {
		if nested := gitlinks(listing); len(nested) > 0 {
			log.Info().Str("directory", wd).Str("repositories", strings.Join(nested, ", ")).
				Msg("Checkpoint does not capture nested git repositories")
			reason = strs.Line(reason) + uncaptured(nested)
		}
	}
	args := []string{"commit-tree", tree, "-m", reason, "--no-gpg-sign"}
	if tip != "" {
		args = []string{"commit-tree", tree, "-p", tip, "-m", reason, "--no-gpg-sign"}
	}
	ok, sha, errs := s.git(wd, step{index: index}, args...)
	if !ok || sha == "" {
		log.Debug().Msg("Checkpoint commit-tree failed: " + errs)
		return "", nil
	}
	update := []string{"update-ref", name, sha}
	if tip != "" {
		update = append(update, tip)
	}
	if ok, _, errs := s.git(wd, step{}, update...); !ok {
		log.Debug().Msg("Checkpoint update-ref failed: " + errs)
		return "", nil
	}
	log.Debug().Str("directory", wd).Str("reason", reason).Str("hash", short(sha)).Msg("Checkpoint taken")
	if prune {
		s.trim(wd, name)
	}
	return sha, nil
}

// short returns the first 8 characters of sha.
func short(sha string) string { return sha[:min(8, len(sha))] }

// oversize reports whether path exceeds the configured per-file size limit.
func (s *Store) oversize(path string) bool {
	if s.fileMB <= 0 {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Size() > int64(s.fileMB)*1024*1024
}

// dropOversize unstages files exceeding the configured per-file size limit in batches of 200.
func (s *Store) dropOversize(wd, index string) {
	if s.fileMB <= 0 {
		return
	}
	ok, listed, _ := s.git(wd, step{index: index}, "ls-files", "--cached", "-z")
	if !ok || listed == "" {
		return
	}
	var large []string
	for _, rel := range strings.Split(listed, "\x00") {
		if rel != "" && s.oversize(filepath.Join(wd, rel)) {
			large = append(large, rel)
		}
	}
	if len(large) == 0 {
		return
	}
	log.Debug().Msgf("Checkpoint: dropping %s (>%s) from index", strs.Count(len(large), "oversize file"),
		s.told(checkpointsconfig.MaxFileSize, fmt.Sprintf("%d MB", s.fileMB)))
	for chunk := range slices.Chunk(large, 200) {
		s.git(wd, step{index: index, allowed: []int{128}}, append([]string{"rm", "--cached", "--quiet", "--"}, chunk...)...)
	}
}

// key returns a comparison key for path, folded to lowercase on Windows.
func key(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(filepath.Clean(path))
	}
	return filepath.Clean(path)
}

// Project resolves the root directory for path using tracked projects, project markers below home, or path's directory.
func (s *Store) Project(path string) string {
	if owner, ok := s.Holding(path); ok {
		return owner
	}
	path = fsx.Written(path)
	candidate := path
	if !fsx.IsDir(path) {
		candidate = filepath.Dir(path)
	}
	broad := map[string]bool{}
	if dir := home(); dir != "" {
		for p := fsx.Resolved(dir); ; p = filepath.Dir(p) {
			broad[key(p)] = true
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	for check := candidate; check != filepath.Dir(check) && !broad[key(check)]; check = filepath.Dir(check) {
		for _, marker := range markers {
			if fsx.Exists(filepath.Join(check, marker)) {
				return check
			}
		}
	}
	return candidate
}

// Holding returns the deepest tracked project root containing path, or ("", false) if none matches.
func (s *Store) Holding(path string) (string, bool) {
	path = fsx.Written(path)
	candidate := path
	if !fsx.IsDir(path) {
		candidate = filepath.Dir(path)
	}
	owner, depth := "", -1
	for _, meta := range s.projects() {
		if meta.Workdir == "" {
			continue
		}
		root := filepath.Clean(meta.Workdir)
		if !fsx.Within(candidate, root) {
			continue
		}
		if parts := len(strings.Split(root, string(filepath.Separator))); parts > depth {
			owner, depth = root, parts
		}
	}
	return owner, owner != ""
}

// Record saves the SHA-256 digest of an agent-written file ("" if deleted) for safe restores. Failures are logged.
func (s *Store) Record(path string) {
	if !s.enabled {
		return
	}
	path = fsx.Written(path)
	sum, _ := fsx.Digest(path)
	if sum == "" && fsx.Exists(path) {
		return
	}
	release, err := lock(s.base)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Recording an agent write failed")
		return
	}
	defer release()
	project := hash(s.Project(path))
	ledger := s.ledger(project)
	ledger[path] = write{SHA256: sum, TS: now()}
	s.keep(project, ledger)
}

// RecordSince marks all paths changed since snapshot sha as agent-written so safe restores can revert shell changes.
func (s *Store) RecordSince(workdir, sha string) {
	if !s.enabled || sha == "" {
		return
	}
	wd := fsx.Written(workdir)
	release, err := lock(s.base)
	if err != nil {
		log.Debug().Str("directory", wd).Err(err).Msg("Recording a command's changes failed")
		return
	}
	defer release()
	ledgers := map[string]map[string]write{}
	for _, rel := range s.changedFrom(wd, sha) {
		path := filepath.Join(wd, rel)
		sum, _ := fsx.Digest(path)
		if sum == "" && fsx.Exists(path) {
			continue
		}
		project := hash(s.Project(path))
		if ledgers[project] == nil {
			ledgers[project] = s.ledger(project)
		}
		ledgers[project][path] = write{SHA256: sum, TS: now()}
	}
	for project, ledger := range ledgers {
		s.keep(project, ledger)
	}
}

// Refusal explains why local checkpoints cannot cover backend, or returns "" if supported.
func Refusal(backend terminal.Backend) string {
	switch {
	case backend.Container:
		return "Checkpoints are disabled when commands run in " + backend.Title + " because those files live in its sandbox, not on this machine."
	case backend.Remote:
		return "Checkpoints are disabled when commands run on " + backend.Title + " because those files live on another machine."
	}
	return ""
}
