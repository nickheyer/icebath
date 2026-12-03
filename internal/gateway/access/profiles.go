package access

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What the engine holds in memory of a profile goes as the profile's folder moves or goes: the files as they were last read, the chats bots
// wrote in and the strangers the person was told of. The files themselves are in the profile's folder and move or go with it
func (a *Access) forget(name string) {
	dir := filepath.Join(a.config.ProfileDir(name), folder)
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.stores, dir)
	for key := range a.loops {
		if key.profile == name {
			delete(a.loops, key)
		}
	}
	kept := a.told[:0]
	for _, told := range a.told {
		if !strings.HasPrefix(told, name+"\x00") {
			kept = append(kept, told)
		}
	}
	a.told = kept
}

// A profile deleted takes the people it let in with its folder
func (a *Access) Delete(name string) error {
	a.forget(name)
	return nil
}

// A profile renamed takes the people it let in with its folder
func (a *Access) Move(old, renamed string) ([]string, error) {
	a.forget(old)
	a.forget(renamed)
	return nil, nil
}

// A profile made from another takes the people the other let in when it took the other's chat apps, and none of them when it did not: a
// copy of every file drops the ones it came with, since the people were let in to write to the other profile's accounts. The pairing codes
// that wait and the threads the bot takes part in never carry over, as they are of chats the other profile is in
func (a *Access) Made(making profile.Making) ([]string, error) {
	if making.Source == "" {
		return nil, nil
	}
	a.forget(making.Profile)
	source, target := filepath.Join(a.config.ProfileDir(making.Source), folder), filepath.Join(a.config.ProfileDir(making.Profile), folder)
	if !making.Channels {
		if err := os.RemoveAll(target); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var errs []error
	for _, name := range []string{waitingFile, threadsFile, lockFile} {
		if err := os.Remove(filepath.Join(target, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(source, peopleFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, errors.Join(errs...)
	case err != nil:
		return nil, errors.Join(append(errs, err)...)
	}
	if err := fsx.Write(filepath.Join(target, peopleFile), data, 0o600); err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	return []string{"Copied the people let in on the chat apps of the profile " + making.Source + "."}, errors.Join(errs...)
}
