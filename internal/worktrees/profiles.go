package worktrees

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Profiles updates worktree records and git worktree links when a profile directory is renamed.
type Profiles struct {
	Worktrees *Worktrees
}

// Delete is a no-op because the worktree record lives inside the deleted profile directory.
func (Profiles) Delete(string) error {
	return nil
}

// moved translates path from oldDir to newDir, returning false if path is outside oldDir.
func moved(path, oldDir, newDir string) (string, bool) {
	rel, err := filepath.Rel(oldDir, path)
	if path == "" || err != nil || !filepath.IsLocal(rel) && rel != "." {
		return path, false
	}
	return filepath.Join(newDir, rel), true
}

// Move rewrites recorded worktree paths inside old's profile directory to newDir and repairs git links.
func (p Profiles) Move(old, renamed string) ([]string, error) {
	cfg := p.Worktrees.config.In(renamed)
	oldDir, newDir := p.Worktrees.config.ProfileDir(old), p.Worktrees.config.ProfileDir(renamed)
	path := recordPath(cfg)
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		return nil, &profile.StoreError{Store: path, Err: err}
	}
	defer release()
	trees := readRecord(cfg)
	repos := map[string][]string{}
	count := 0
	for i, tree := range trees {
		treePath, inPath := moved(tree.Path, oldDir, newDir)
		repo, inRepo := moved(tree.Repo, oldDir, newDir)
		if !inPath && !inRepo {
			continue
		}
		trees[i].Path, trees[i].Repo = treePath, repo
		repos[repo] = append(repos[repo], treePath)
		count++
	}
	if count == 0 {
		return nil, nil
	}
	if err := writeRecord(cfg, trees); err != nil {
		return nil, &profile.StoreError{Store: path, Err: err}
	}
	var errs []error
	for repo, paths := range repos {
		if !fsx.Exists(filepath.Join(repo, ".git")) {
			continue
		}
		result, err := run(context.Background(), repo, nil, time.Minute, append([]string{"worktree", "repair"}, paths...)...)
		if err == nil && result.Code != 0 {
			err = errors.New(strings.TrimSpace(result.Stderr))
		}
		if err != nil {
			errs = append(errs, &profile.StoreError{Store: repo, Err: fmt.Errorf("`git worktree repair` failed: %w", err)})
		}
	}
	return []string{fmt.Sprintf("Updated %s in the worktree record.", strs.Count(count, "worktree"))}, errors.Join(errs...)
}
