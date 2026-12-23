package access

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Memory state for a profile tracks its directory changes: cached files, active bot chats, and notified strangers.
// On-disk files inside the profile directory move or get deleted with it.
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

// Delete discards in-memory access state for a deleted profile; its directory is removed separately.
func (a *Access) Delete(name string) error {
	a.forget(name)
	return nil
}

// Move updates in-memory access state when a profile is renamed.
func (a *Access) Move(old, renamed string) ([]string, error) {
	a.forget(old)
	a.forget(renamed)
	return nil, nil
}

// Made copies approved chat app users only when the new profile copies the source profile's chat apps,
// dropping copied allowlists otherwise because users were approved for the source profile's accounts.
// Pending pairing codes and bot loop state never carry over to a new profile.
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
	return []string{"Copied approved chat app users from profile " + making.Source + "."}, errors.Join(errs...)
}
