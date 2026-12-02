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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a delete, rename or identity retry did, and whether every feature settled what it keeps under the name
type Done struct {
	Path string
	// Name the profile has now, or the name the default profile shows
	Name string
	// What was done besides the act itself, and what failed, each a sentence; the act stands all the same
	Done, Failed []string
	Settled      bool
	// Why a delete failed once nothing could stop it
	Failure string
	// Other windows work on the profile, so nothing changed: asked again with Others, the act goes ahead and they follow
	Windows int
}

// Who asks for a rename or delete: the window that asks, which never counts among the windows on the profile, and whether to go ahead
// while other windows work on it, which follow a rename and move to the default profile after a delete
type Asking struct {
	Window string
	Others bool
}

// Holds the renames and deletes of this process and of every other icebath of this computer off while one goes on, and counts the
// windows on the profile besides the one that asks: zero to go ahead. The release is nil when the act must not go ahead
func (p *Profiles) acting(name string, by Asking) (release func(), windows int, err error) {
	p.moving.Lock()
	unlock, err := p.lockMoving(context.Background(), movingWait)
	if err != nil {
		p.moving.Unlock()
		return nil, 0, err
	}
	release = func() {
		unlock()
		p.moving.Unlock()
	}
	if windows = p.Windows(by.Window)[name]; windows > 0 && !by.Others {
		release()
		return nil, windows, nil
	}
	return release, 0, nil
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

// Deletes a profile: every feature stops what it runs for it and removes what it keeps of it, then its folder goes. Deleting the profile in
// use switches to the default one first, and the profile icebath opens with goes back to the default when it was this one, even when the
// folder would not go. While other windows work on it nothing changes unless the one asking says to go ahead, and then they move to the
// default profile. A profile with something under way, or one a feature counts on, such as a member of a room, is not deleted
func (p *Profiles) Delete(name string, by Asking) (Done, error) {
	canon, err := Normalize(name)
	if err != nil {
		return Done{}, err
	}
	if canon == Default {
		return Done{}, &ValueError{fmt.Sprintf("The default profile in %s can't be deleted. To remove everything icebath keeps, delete %s.",
			p.Dir(Default), p.config.Dir())}
	}
	if canon, err = Canon(canon); err != nil {
		return Done{}, err
	}
	if !p.config.Exists(canon) {
		return Done{}, unknown(canon)
	}
	release, windows, err := p.acting(canon, by)
	if release == nil {
		return Done{Name: canon, Windows: windows}, err
	}
	defer release()
	// Another icebath may have deleted it while this one waited for its turn
	if !p.config.Exists(canon) {
		return Done{}, unknown(canon)
	}
	if why := p.Registry.Holds(canon); why != "" {
		return Done{}, &ValueError{why}
	}
	if why := p.Registry.Needs(canon); why != "" {
		return Done{}, &ValueError{why}
	}
	dir := p.Dir(canon)
	done := Done{Path: dir, Name: canon, Settled: true}
	if canon == p.Active() {
		if err := p.use(Default); err != nil {
			return Done{}, err
		}
		done.Done = append(done.Done, "The default profile is in use now.")
	}
	// The windows on it move to the default profile, told so, whatever else fails from here on
	defer p.gone(canon)
	for _, err := range failures(p.Registry.Delete(canon)) {
		done.Settled = false
		done.Failed = append(done.Failed, failed(true, err))
	}
	p.config.Forget(canon)
	if removeErr := removeTree(dir); removeErr == nil {
		done.Done = append(done.Done, "Removed the folder "+fsx.Tilde(dir)+".")
	} else {
		done.Failure = fmt.Sprintf("The folder %s could not be removed: %s.", dir, failure(removeErr))
	}
	if p.Opening() == canon && p.SetOpening(Default) == nil {
		done.Done = append(done.Done, "A new icebath window opens with the default profile from now on.")
	}
	return done, nil
}

// Renames a profile: what runs for it stops, its folder moves, every feature moves what it keeps under the old name, and the profile in use,
// the one icebath opens with and the windows on it follow. While other windows work on it nothing changes unless the one asking says to go
// ahead. Renaming the default profile only sets the name it shows
func (p *Profiles) Rename(old, renamed string, by Asking) (Done, error) {
	oldCanon, err := Canon(old)
	if err != nil {
		return Done{}, err
	}
	if oldCanon == Default {
		return p.displayName(renamed)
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
	if !p.config.Exists(oldCanon) {
		return Done{}, unknown(oldCanon)
	}
	if fsx.Lexists(newDir) {
		return Done{}, taken(newCanon)
	}
	release, windows, err := p.acting(oldCanon, by)
	if release == nil {
		return Done{Name: oldCanon, Windows: windows}, err
	}
	defer release()
	// Another icebath may have taken either name while this one waited for its turn
	if !p.config.Exists(oldCanon) {
		return Done{}, unknown(oldCanon)
	}
	if fsx.Lexists(newDir) {
		return Done{}, taken(newCanon)
	}
	if why := p.Registry.Holds(oldCanon); why != "" {
		return Done{}, &ValueError{why}
	}
	done := Done{Path: newDir, Name: newCanon, Settled: true}
	if err := p.Registry.Stop(oldCanon); err != nil {
		done.Failed = append(done.Failed, fmt.Sprintf("Some of what runs for %s could not be stopped: %s", oldCanon, strs.Sentence(err.Error())))
	}
	p.config.Forget(oldCanon)
	if err := os.Rename(oldDir, newDir); err != nil {
		return Done{}, err
	}
	// The windows on it work on the new name from now on, told so, whatever else fails from here on
	defer p.moved(oldCanon, newCanon, by.Window)
	history := ReadMeta(newDir).PreviousNames
	if !slices.Contains(history, oldCanon) {
		history = append(history, oldCanon)
	}
	// The history only tells; a rename it could not record is no failure
	WriteMeta(newDir, MetaUpdate{PreviousNames: &history})
	if p.Active() == oldCanon {
		if err := p.use(newCanon); err != nil {
			return done, err
		}
	}
	if p.Opening() == oldCanon && p.SetOpening(newCanon) == nil {
		done.Done = append(done.Done, "A new icebath window opens with "+newCanon+" from now on.")
	}
	moved, broken := p.migrate(oldCanon, newCanon)
	done.Done, done.Failed, done.Settled = append(done.Done, moved...), append(done.Failed, broken...), len(broken) == 0
	return done, nil
}

// Has every feature move what it keeps under the old name to the new one: what moved and what did not, each a sentence
func (p *Profiles) migrate(old, renamed string) (moved, broken []string) {
	moved, err := p.Registry.Move(old, renamed)
	for _, err := range failures(err) {
		broken = append(broken, failed(false, err))
	}
	return moved, broken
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
	return Done{Path: dir, Name: cmp.Or(cleaned, Default), Settled: true}, nil
}

// Removes again what the features keep of a deleted profile, for a delete whose removal of it failed: a line for each that failed again
func (p *Profiles) PurgeIdentity(name string) (Done, error) {
	canon, err := Canon(name)
	if err != nil {
		return Done{}, err
	}
	if canon == Default {
		return Done{}, &ValueError{"Only the delete of a profile is finished here, and the default profile can't be deleted."}
	}
	if p.config.Exists(canon) {
		return Done{}, &ValueError{fmt.Sprintf("The profile %s still exists, so there is no delete of it to finish.", canon)}
	}
	done := Done{Name: canon, Settled: true}
	for _, err := range failures(p.Registry.Delete(canon)) {
		done.Settled = false
		done.Failed = append(done.Failed, failed(true, err))
	}
	return done, nil
}

// Moves again what the features keep under a renamed profile's old name, for a rename whose move of it failed: what moved and what did not
func (p *Profiles) MigrateIdentity(old, renamed string) (Done, error) {
	oldCanon, err := Canon(old)
	if err != nil {
		return Done{}, err
	}
	newCanon, err := Canon(renamed)
	if err != nil {
		return Done{}, err
	}
	if oldCanon == Default || newCanon == Default {
		return Done{}, &ValueError{"Only the rename of a profile is finished here, and the default profile keeps its name."}
	}
	if !p.config.Exists(newCanon) {
		return Done{}, unknown(newCanon)
	}
	moved, broken := p.migrate(oldCanon, newCanon)
	return Done{Path: p.Dir(newCanon), Name: newCanon, Done: moved, Failed: broken, Settled: len(broken) == 0}, nil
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
