package skills

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// taps returns user-configured GitHub repositories in registration order.
func (r *run) taps() ([]tap, error) {
	data, err := os.ReadFile(r.tapsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		Taps []tap `json:"taps"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\uFEFF")), &file); err != nil {
		return nil, fmt.Errorf("failed to parse skill sources file %s: %w", r.tapsPath(), err)
	}
	return slices.DeleteFunc(file.Taps, func(t tap) bool { return t.Repo == "" }), nil
}

// updateTaps atomically updates taps.json under lock when change reports modifications.
func (r *run) updateTaps(ctx context.Context, change func(taps []tap) ([]tap, bool)) (bool, error) {
	release, err := skills.Hold(ctx, r.tapsPath()+".lock")
	if err != nil {
		return false, err
	}
	defer release()
	taps, err := r.taps()
	if err != nil {
		return false, err
	}
	taps, changed := change(taps)
	if !changed {
		return false, nil
	}
	if taps == nil {
		taps = []tap{}
	}
	data, err := json.MarshalIndent(map[string]any{"taps": taps}, "", "  ")
	if err != nil {
		return false, err
	}
	return true, fsx.Replace(r.tapsPath(), append(data, '\n'), 0o644)
}

// addTap registers repo with path (default "skills/") or updates path on an existing tap;
// returns false if nothing changed.
func (r *run) addTap(ctx context.Context, repo, path string) (bool, error) {
	return r.updateTaps(ctx, func(taps []tap) ([]tap, bool) {
		at := slices.IndexFunc(taps, func(t tap) bool { return t.Repo == repo })
		switch {
		case at < 0:
			return append(taps, tap{Repo: repo, Path: cmp.Or(path, "skills/")}), true
		case path == "" || taps[at].Path == path:
			return taps, false
		}
		taps[at].Path = path
		return taps, true
	})
}

// tapFolder normalizes a relative skills subfolder path with a trailing slash.
func tapFolder(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	folder, err := clean(path, "folder", true)
	if err != nil {
		return "", err
	}
	return folder + "/", nil
}

// removeTap deletes repo from configured taps and reports whether any entry was removed.
func (r *run) removeTap(ctx context.Context, repo string) (bool, error) {
	return r.updateTaps(ctx, func(taps []tap) ([]tap, bool) {
		kept := slices.DeleteFunc(slices.Clone(taps), func(t tap) bool { return t.Repo == repo })
		return kept, len(kept) != len(taps)
	})
}
