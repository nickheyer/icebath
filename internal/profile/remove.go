package profile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Done summarizes the outcome of a profile deletion or rename.
type Done struct {
	Path string
	// Resulting profile name, or the default profile's display name.
	Name string
	// Completed side actions and non-fatal warnings; failed steps are retried by peer processes and on next startup.
	Done, Failed []string
	// Error message if deleting the profile directory itself failed.
	Failure string
	// Number of other windows holding the profile when confirmation is needed.
	Windows int
}

// removeTree deletes dir without following a root symlink. fsx.RemoveTree gives folders owner permissions when a removal is refused,
// so read-only module caches go too.
func removeTree(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return os.Remove(dir)
	}
	return fsx.RemoveTree(dir)
}

// Delete stops work on profile name across all processes, cleans up feature data, and removes the profile directory.
// Windows holding it and the start profile fall back to default, and the Windows count asks for confirmation first if Others is false.
func (p *Profiles) Delete(name string, by Asking) (Done, error) {
	canon, err := Normalize(name)
	if err != nil {
		return Done{}, err
	}
	if canon == Default {
		return Done{}, &ValueError{fmt.Sprintf("Cannot delete the default profile in %s. To remove all icebath data, delete %s.",
			p.Dir(Default), p.config.Dir())}
	}
	// Allow deleting profile directories even when their names fail current validation rules.
	if valid, err := Canon(canon); err == nil {
		canon = valid
	} else if !p.config.Exists(canon) {
		return Done{}, err
	}
	dir := p.Dir(canon)
	done := Done{Path: dir, Name: canon}
	check := func() error {
		// Re-check existence in case another icebath process deleted the profile while waiting for the lock.
		if !p.config.Exists(canon) {
			return unknown(canon)
		}
		if why := p.Registry.Needs(canon); why != "" {
			return &ValueError{why}
		}
		return nil
	}
	windows, err := p.act(context.Background(), actDelete, []string{canon}, "", by, check, func() (bool, error) {
		if canon == p.Start() {
			if err := p.config.Use(Default); err != nil {
				return false, err
			}
			done.Done = append(done.Done, "The server moved to the default profile.")
		}
		// Move local windows to the default profile even if subsequent cleanup fails.
		defer p.gone(canon)
		settled := true
		for _, err := range failures(p.Registry.Delete(canon)) {
			settled = false
			done.Failed = append(done.Failed, failed(true, err))
		}
		p.config.Forget(canon)
		if removeErr := removeTree(dir); removeErr == nil {
			done.Done = append(done.Done, "Removed directory "+filepath.Clean(dir)+".")
		} else {
			done.Failure = fmt.Sprintf("Could not remove directory %s: %s.", dir, failure(removeErr))
		}
		if p.Opening() == canon && p.SetOpening(Default) == nil {
			done.Done = append(done.Done, "The default profile is the start profile now.")
		}
		return settled, nil
	})
	if windows > 0 {
		return Done{Name: canon, Windows: windows}, nil
	}
	if err != nil {
		return Done{}, err
	}
	return done, nil
}

// Rename renames a profile directory, migrates feature state, and updates the windows holding it, the start profile and its launchers.
// Renaming the default profile updates only its display name.
func (p *Profiles) Rename(old, renamed string, by Asking) (Done, error) {
	oldCanon, err := Normalize(old)
	if err != nil {
		return Done{}, err
	}
	if oldCanon == Default {
		return p.displayName(renamed)
	}
	// Allow renaming existing directories even when their names fail current validation rules.
	if valid, err := Canon(oldCanon); err == nil {
		oldCanon = valid
	} else if !p.config.Exists(oldCanon) {
		return Done{}, err
	}
	newCanon, err := Canon(renamed)
	if err != nil {
		return Done{}, err
	}
	if newCanon == Default {
		return Done{}, &ValueError{"Cannot rename a profile to default, which is reserved for the built-in profile."}
	}
	if backend, err := p.config.Backend(); err != nil {
		return Done{}, err
	} else if backend != "file" {
		return Done{}, &ValueError{fmt.Sprintf("Cannot rename %s because its settings are stored in the %q backend, "+
			"which does not support renaming. Nothing changed.", oldCanon, backend)}
	}
	oldDir, newDir := p.Dir(oldCanon), p.Dir(newCanon)
	done := Done{Path: newDir, Name: newCanon}
	check := func() error {
		// Re-check existence and target availability after acquiring the lock.
		if !p.config.Exists(oldCanon) {
			return unknown(oldCanon)
		}
		if fsx.Lexists(newDir) {
			return taken(newCanon)
		}
		return nil
	}
	windows, err := p.act(context.Background(), actRename, []string{oldCanon}, newCanon, by, check, func() (bool, error) {
		// Check all registrants that can block renaming before moving the folder while work is stopped
		// (for example, queued session input, uncertain turn outcomes, external process locks, or name collisions).
		// Rejecting after moving the folder would leave records referencing a deleted profile name.
		if err := p.Registry.CheckMove(oldCanon, newCanon); err != nil {
			why := err.Error()
			if store, ok := errors.AsType[*StoreError](err); ok {
				why = store.Err.Error()
			}
			return false, &ValueError{fmt.Sprintf("Cannot rename %s right now: %s. Nothing changed.", oldCanon,
				strings.TrimRight(strs.Lower(why), "."))}
		}
		p.config.Forget(oldCanon)
		if err := os.Rename(oldDir, newDir); err != nil {
			return false, err
		}
		// Update local windows to the new profile name regardless of subsequent migration errors.
		defer p.moved(oldCanon, newCanon, by.Window)
		history := ReadMeta(newDir).PreviousNames
		if !slices.Contains(history, oldCanon) {
			history = append(history, oldCanon)
		}
		// Recording name history is best-effort.
		WriteMeta(newDir, MetaUpdate{PreviousNames: &history})
		if p.Start() == oldCanon {
			if err := p.config.Use(newCanon); err != nil {
				done.Failed = append(done.Failed, strs.Sentence(err.Error()))
			}
		}
		if p.Opening() == oldCanon && p.SetOpening(newCanon) == nil {
			done.Done = append(done.Done, "Profile "+newCanon+" stays the start profile.")
		}
		moved, err := p.Registry.Move(oldCanon, newCanon)
		done.Done = append(done.Done, moved...)
		for _, err := range failures(err) {
			done.Failed = append(done.Failed, failed(false, err))
		}
		return err == nil, nil
	})
	if windows > 0 {
		return Done{Name: oldCanon, Windows: windows}, nil
	}
	if err != nil {
		return Done{}, err
	}
	return done, nil
}

// displayName sets or clears the display name for the default profile while keeping its canonical name "default".
func (p *Profiles) displayName(name string) (Done, error) {
	cleaned := strings.TrimSpace(name)
	if strings.EqualFold(cleaned, Default) {
		cleaned = ""
	}
	if n := utf8.RuneCountInString(cleaned); n > 64 {
		return Done{}, &ValueError{fmt.Sprintf("Display name is %s long, exceeding the 64-character limit.", strs.Counted(float64(n), "characters"))}
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	dir := p.Dir(Default)
	if err := WriteMeta(dir, MetaUpdate{DisplayName: &cleaned}); err != nil {
		return Done{}, err
	}
	return Done{Path: dir, Name: cmp.Or(cleaned, Default)}, nil
}
