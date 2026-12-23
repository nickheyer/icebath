package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Hosted reports whether cfg's profile runs on a hosted sandbox, where this computer's note files and memory services are never read
// or written on its behalf.
func Hosted(cfg *config.Config) bool {
	_, hosted := terminal.Hosted(cfg)
	return hosted
}

// HostedRefusal is what the memory tools answer for a hosted profile.
const HostedRefusal = "Memory is not available for a hosted profile."

// Erased describes a note file that a reset erased, or would erase in a preview.
type Erased struct {
	Target, Path string
	// Bytes is the file size and Entries the number of entries it held before erasing.
	Bytes   int64
	Entries int
}

// ResetTargets resolves a reset target word: "all", "notes" (or "memory"), or "user".
func ResetTargets(word string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "all":
		return []string{Notes, User}, nil
	case "notes", Notes:
		return []string{Notes}, nil
	case User:
		return []string{User}, nil
	}
	return nil, fmt.Errorf("There is no note file named %q. Say all, notes, or user.", word)
}

// Reset erases the note files for targets, or only reports what it would erase when preview is true. Files that do not exist are
// left out of the result. A hosted profile is refused, as its memory lives on its sandbox and nothing here is read or erased for it.
func (m *Memory) Reset(ctx context.Context, cfg *config.Config, targets []string, preview bool) ([]Erased, error) {
	own := m.Own(cfg)
	if Hosted(own) {
		return nil, errors.New(HostedRefusal + " Its memory lives on its hosted sandbox.")
	}
	store := m.StoreOf(own)
	var out []Erased
	var errs []error
	for _, target := range targets {
		erased, ok, err := store.erase(ctx, target, preview)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			out = append(out, erased)
		}
	}
	return out, errors.Join(errs...)
}

// erase removes target's note file under its write lock, with the timestamps recorded for its entries. ok is false when the file did
// not exist.
func (s *Store) erase(ctx context.Context, target string, preview bool) (Erased, bool, error) {
	path := s.Path(target)
	release, err := fsx.Lock(ctx, path+".lock", lockWait)
	if err != nil {
		return Erased{}, false, err
	}
	defer release()
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Erased{}, false, nil
	}
	if err != nil {
		return Erased{}, false, fmt.Errorf("Failed to read %s: %w", filepath.Base(path), err)
	}
	raw, _ := readFile(path)
	erased := Erased{Target: target, Path: path, Bytes: info.Size(), Entries: len(Parse(raw))}
	if preview {
		return erased, true, nil
	}
	err = os.Remove(path)
	notesRead.forget(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Erased{}, false, fmt.Errorf("Failed to erase %s: %w", filepath.Base(path), err)
	}
	s.stamp(ctx, target, nil, nil, info.ModTime())
	return erased, true, nil
}

// ResetSaid summarizes a reset, or what a preview found to erase, naming each file with its size.
func ResetSaid(erased []Erased, preview bool) string {
	if len(erased) == 0 {
		return "There are no notes to erase."
	}
	files := make([]string, 0, len(erased))
	for _, file := range erased {
		files = append(files, fmt.Sprintf("%s (%s, %s, %s)", Title(file.Target), file.Path, strs.Count(file.Entries, "entry"),
			strs.Bytes(file.Bytes)))
	}
	if preview {
		return "This erases " + strs.And(files) + ". It cannot be undone."
	}
	return "Erased " + strs.And(files) + "."
}
