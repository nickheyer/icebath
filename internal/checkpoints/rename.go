package checkpoints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Rekey migrates tracked projects moved from oldRoot to newRoot during a profile rename, returning the migrated count.
func (s *Store) Rekey(oldRoot, newRoot string) (int, error) {
	if !s.made() {
		return 0, nil
	}
	if !git.Installed(machine()) {
		return 0, errors.New("Could not move checkpoints for the renamed profile because git is not installed or not on your PATH.")
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		return 0, err
	}
	defer release()
	from, to := fsx.Written(oldRoot), fsx.Written(newRoot)
	migrated := 0
	var errs []error
	for _, meta := range s.projects() {
		if meta.Workdir == "" {
			continue
		}
		rel, err := filepath.Rel(from, fsx.Written(meta.Workdir))
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		workdir := filepath.Join(to, rel)
		if !fsx.IsDir(workdir) {
			continue
		}
		if err := s.rekeyProject(meta, fsx.Written(meta.Workdir), fsx.Written(workdir)); err != nil {
			errs = append(errs, fmt.Errorf("Could not move checkpoints from %s to %s for the renamed profile: %w", meta.Workdir, workdir, err))
			continue
		}
		migrated++
	}
	// Update directory paths in active background command records so changes are tracked at the new location.
	for _, h := range s.records() {
		rel, err := filepath.Rel(from, h.Dir)
		if err != nil || !filepath.IsLocal(rel) || !fsx.IsDir(filepath.Join(to, rel)) {
			continue
		}
		h.Dir = filepath.Join(to, rel)
		data, err := json.Marshal(h)
		if err == nil {
			err = fsx.Write(s.heldPath(h.Session, h.Call), data, 0o600)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("Could not update background command record to %s for the renamed profile: %w", h.Dir, err))
		}
	}
	return migrated, errors.Join(errs...)
}

// rekeyProject migrates a single project's metadata, write ledger, and ref to its new path hash.
func (s *Store) rekeyProject(meta project, old, workdir string) error {
	newHash := hash(workdir)
	oldRef, newRef := ref(meta.Hash), ref(newHash)
	oldTip, newTip := s.tip(workdir, oldRef), s.tip(workdir, newRef)
	if oldTip != "" && newTip != "" {
		if ok, _, _ := s.git(workdir, step{allowed: []int{1}}, "merge-base", "--is-ancestor", oldTip, newTip); !ok {
			return fmt.Errorf("%s already exists and does not descend from %s.", newRef, oldRef)
		}
	}
	if !fsx.Exists(s.meta(newHash)) {
		moved := meta
		moved.Workdir = workdir
		if dev, ino, err := identity(filepath.Dir(workdir)); err == nil && dev != 0 && ino != 0 {
			moved.ParentDev, moved.ParentIno = dev, ino
		}
		data, err := json.Marshal(moved)
		if err != nil {
			return err
		}
		if err := fsx.Write(s.meta(newHash), data, 0o600); err != nil {
			return err
		}
	}
	if fsx.Exists(s.ledgerPath(meta.Hash)) {
		ledger := map[string]write{}
		for path, entry := range s.ledger(meta.Hash) {
			if rel, err := filepath.Rel(old, path); err == nil && filepath.IsLocal(rel) {
				path = filepath.Join(workdir, rel)
			}
			ledger[path] = entry
		}
		maps.Copy(ledger, s.ledger(newHash))
		s.keep(newHash, ledger)
	}
	if oldTip != "" {
		if newTip == "" {
			if ok, _, errs := s.git(workdir, step{}, "update-ref", newRef, oldTip); !ok {
				return fmt.Errorf("could not create %s: %s", newRef, errs)
			}
		}
		if ok, _, _ := s.git(workdir, step{}, "update-ref", "-d", oldRef); !ok {
			return fmt.Errorf("could not delete %s.", oldRef)
		}
	}
	// Carry over checkpoint ID aliases unless the target path already has its own checkpoints.
	if newTip == "" && fsx.Exists(s.aliasPath(meta.Hash)) {
		if err := os.MkdirAll(filepath.Dir(s.aliasPath(newHash)), 0o700); err == nil {
			os.Rename(s.aliasPath(meta.Hash), s.aliasPath(newHash))
		}
	}
	for _, path := range []string{s.meta(meta.Hash), s.ledgerPath(meta.Hash), s.index(meta.Hash), s.aliasPath(meta.Hash)} {
		os.Remove(path)
	}
	return nil
}
