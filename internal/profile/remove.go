package profile

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a delete or rename did
type Done struct {
	Path string
	// Name the profile has now, or the name the default profile shows
	Name string
	// What was done besides the act itself, and what failed, each a sentence; the act stands all the same, and every terminal tries what
	// failed again as it follows the act and at its next start
	Done, Failed []string
	// Why a delete failed once nothing could stop it
	Failure string
	// Other terminals are on the profile, so nothing changed: asked again with Others, the act goes ahead and they follow
	Windows int
}

// Removes a tree, giving the owner rights on what refuses once before trying again, never through a link at its root
func removeTree(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return os.Remove(dir)
	}
	if err := os.RemoveAll(dir); err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			os.Chmod(at, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// Deletes a profile: every process stops what it runs for it, every feature removes what it keeps of it, then its folder goes. The profile
// a terminal started on becomes the default one, and so does the profile a new terminal opens with when it was this one, even when the
// folder would not go. While other terminals are on it nothing changes unless the one asking says to go ahead, and then they move to the
// default profile. A profile with something under way in any process, or one a feature counts on, such as a member of a room, is not
// deleted
func (p *Profiles) Delete(name string, by Asking) (Done, error) {
	canon, err := Normalize(name)
	if err != nil {
		return Done{}, err
	}
	if canon == Default {
		return Done{}, &ValueError{fmt.Sprintf("The default profile in %s can't be deleted. To remove everything icebath keeps, delete %s.",
			p.Dir(Default), p.config.Dir())}
	}
	// A folder whose name breaks the rule of names, such as one made by hand, can still be deleted
	if valid, err := Canon(canon); err == nil {
		canon = valid
	} else if !p.config.Exists(canon) {
		return Done{}, err
	}
	dir := p.Dir(canon)
	done := Done{Path: dir, Name: canon}
	check := func() error {
		// Another terminal may have deleted it while this one waited for its turn
		if !p.config.Exists(canon) {
			return unknown(canon)
		}
		if why := p.Registry.Needs(canon); why != "" {
			return &ValueError{why}
		}
		return nil
	}
	windows, err := p.act(actDelete, []string{canon}, "", by, check, func() (bool, error) {
		if canon == p.Start() {
			if err := p.config.Use(Default); err != nil {
				return false, err
			}
			done.Done = append(done.Done, "This terminal is on the default profile now.")
		}
		// The windows on it move to the default profile, told so, whatever else fails from here on
		defer p.gone(canon)
		settled := true
		for _, err := range failures(p.Registry.Delete(canon)) {
			settled = false
			done.Failed = append(done.Failed, failed(true, err))
		}
		p.config.Forget(canon)
		if removeErr := removeTree(dir); removeErr == nil {
			done.Done = append(done.Done, "Removed the folder "+fsx.Tilde(dir)+".")
		} else {
			done.Failure = fmt.Sprintf("The folder %s could not be removed: %s.", dir, failure(removeErr))
		}
		if p.Opening() == canon && p.SetOpening(Default) == nil {
			done.Done = append(done.Done, "New terminals now open with the default profile.")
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

// Renames a profile: every process stops what it runs for it, its folder moves, every feature moves what it keeps under the old name, and
// the profile a terminal started on, the one a new terminal opens with, the terminals on it and its shell command follow. While other
// terminals are on it nothing changes unless the one asking says to go ahead. Renaming the default profile only sets the name it shows
func (p *Profiles) Rename(old, renamed string, by Asking) (Done, error) {
	oldCanon, err := Normalize(old)
	if err != nil {
		return Done{}, err
	}
	if oldCanon == Default {
		return p.displayName(renamed)
	}
	// A folder whose name breaks the rule of names, such as one made by hand, can still be renamed to a name that keeps it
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
		return Done{}, &ValueError{"No profile can be renamed to default, because that is the name of the built-in profile."}
	}
	if backend, err := p.config.Backend(); err != nil {
		return Done{}, err
	} else if backend != "file" {
		return Done{}, &ValueError{fmt.Sprintf("%s can't be renamed, because its settings are kept in the %q settings store under that name, "+
			"which can't rename them. Nothing changed.", oldCanon, backend)}
	}
	oldDir, newDir := p.Dir(oldCanon), p.Dir(newCanon)
	done := Done{Path: newDir, Name: newCanon}
	check := func() error {
		// Another terminal may have taken either name while this one waited for its turn
		if !p.config.Exists(oldCanon) {
			return unknown(oldCanon)
		}
		if fsx.Lexists(newDir) {
			return taken(newCanon)
		}
		return nil
	}
	windows, err := p.act(actRename, []string{oldCanon}, newCanon, by, check, func() (bool, error) {
		p.config.Forget(oldCanon)
		if err := os.Rename(oldDir, newDir); err != nil {
			return false, err
		}
		// The windows on it are on the new name from now on, told so, whatever else fails from here on
		defer p.moved(oldCanon, newCanon, by.Window)
		history := ReadMeta(newDir).PreviousNames
		if !slices.Contains(history, oldCanon) {
			history = append(history, oldCanon)
		}
		// The history only tells; a rename it could not record is no failure
		WriteMeta(newDir, MetaUpdate{PreviousNames: &history})
		if p.Start() == oldCanon {
			if err := p.config.Use(newCanon); err != nil {
				done.Failed = append(done.Failed, strs.Sentence(err.Error()))
			}
		}
		if p.Opening() == oldCanon && p.SetOpening(newCanon) == nil {
			done.Done = append(done.Done, "New terminals now open with "+newCanon+".")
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

// Sets the name the default profile shows, or clears it for no name so it shows as default again, its name staying default: the name
// it shows now
func (p *Profiles) displayName(name string) (Done, error) {
	cleaned := strings.TrimSpace(name)
	if strings.EqualFold(cleaned, Default) {
		cleaned = ""
	}
	if n := utf8.RuneCountInString(cleaned); n > 64 {
		return Done{}, &ValueError{fmt.Sprintf("The name is %s long, and the most it can be is 64.", strs.Counted(float64(n), "characters"))}
	}
	dir := p.Dir(Default)
	if err := WriteMeta(dir, MetaUpdate{DisplayName: &cleaned}); err != nil {
		return Done{}, err
	}
	return Done{Path: dir, Name: cmp.Or(cleaned, Default)}, nil
}

// Sets a profile's description, the default profile's included
func (p *Profiles) SetDescription(name, description string) error {
	canon, err := Normalize(name)
	if err != nil {
		return err
	}
	if canon != Default {
		if canon, err = Canon(canon); err != nil {
			return err
		}
	}
	if !p.Exists(canon) {
		return missing(canon)
	}
	auto := false
	return WriteMeta(p.Dir(canon), MetaUpdate{Description: &description, DescriptionAuto: &auto})
}
