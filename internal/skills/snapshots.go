package skills

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/skills/snapshots"
)

// Snapshots returns the curator backup snapshot store for the active profile.
func (s *Scope) Snapshots() snapshots.Store {
	return snapshots.Store{Dir: filepath.Join(s.Home(), ".curator_backups")}
}

// Snapshot captures a backup snapshot of the profile's skills directory.
func (s *Scope) Snapshot(reason, run string) (snapshots.Snapshot, error) {
	return s.Snapshots().Take(s.Dir(), reason, run, time.Now())
}

// RestoreSnapshot restores the full skills tree or a single skill folder from snapshot id after taking a safety snapshot.
// Usage counts, pins, and locks from since the snapshot are preserved for full restores, and restored skills are unarchived.
func (s *Scope) RestoreSnapshot(ctx context.Context, id, folder string) (string, error) {
	// Normalize folder so "." and "/" map to a full-tree restore.
	folder = strings.Trim(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(folder))), "/")
	store := s.Snapshots()
	snap, err := store.Get(id)
	if err != nil {
		return "", err
	}
	ctx, release, err := hold(ctx, s.usageFile()+".lock")
	if err != nil {
		return "", err
	}
	defer release()
	current, err := s.Usage()
	if err != nil {
		return "", err
	}
	safety, err := store.Take(s.Dir(), "Before restoring snapshot "+id, "", time.Now())
	if err != nil && !errors.Is(err, snapshots.ErrNoTree) {
		return "", fmt.Errorf("Failed to snapshot current skills before restore: %s.", pathError(err))
	}
	// Preserve stranded backup info if Restore moved aside existing files.
	stranded := ""
	if err := store.Restore(snap, s.Dir(), folder); err != nil {
		if _, ok := errors.AsType[*snapshots.Stranded](err); !ok {
			return "", err
		}
		stranded = " " + err.Error()
	}
	drop(kept, &kept.usage, s.usageFile())
	s.registry.Forget()
	if folder == "" {
		if err := s.update(ctx, func(usage map[string]*Record) (bool, error) {
			return carry(usage, current), nil
		}); err != nil {
			return "", err
		}
	}
	files, err := snapshots.Files(snap)
	if err != nil {
		return "", err
	}
	// Record each skill's state at snapshot time so restored skills resume that state.
	was := map[string]string{}
	var raw map[string]json.RawMessage
	// Strip optional BOM before unmarshaling usage records.
	if json.Unmarshal(bytes.TrimPrefix(files[filepath.Base(s.usageFile())], []byte{0xef, 0xbb, 0xbf}), &raw) == nil {
		for name, body := range raw {
			var record Record
			if json.Unmarshal(body, &record) == nil {
				was[name] = record.State
			}
		}
	}
	var revived []string
	held := folder == ""
	for rel := range files {
		dir := path.Dir(rel)
		within := folder == "" || dir == folder || strings.HasPrefix(dir, folder+"/")
		held = held || within
		if path.Base(rel) != "SKILL.md" || !within {
			continue
		}
		name := readName(filepath.Join(s.Dir(), filepath.FromSlash(rel)), path.Base(dir))
		back := s.unarchive(snap.Created, name, path.Base(dir))
		state := cmp.Or(was[name], StateActive)
		if state == StateArchived {
			state = StateActive
		}
		if record, err := s.Record(name); err == nil && cmp.Or(record.State, StateActive) != state && s.setState(ctx, name, state, nil) == nil &&
			state == StateActive {
			back = true
		}
		if back {
			revived = append(revived, name)
		}
	}
	s.registry.Forget()
	when := snap.Created.Local().Format("2 January 2006 at 15:04")
	said := fmt.Sprintf("Restored skills to %s.", when)
	switch {
	case !held:
		said = fmt.Sprintf("Removed %s because it did not exist on %s.", folder, when)
	case folder != "":
		said = fmt.Sprintf("Restored %s to %s.", folder, when)
	}
	if len(revived) > 0 {
		said += " Restored to active: " + strings.Join(sortedList(revived), ", ") + "."
	}
	if safety.ID != "" {
		said += " Previous state saved in snapshot " + safety.ID + "."
	}
	return said + stranded, nil
}

// carry merges usage counts, timestamps, pins, and locks from current into restored records.
func carry(restored, current map[string]*Record) bool {
	later := func(a, b string) string {
		ta, errA := time.Parse(time.RFC3339Nano, a)
		tb, errB := time.Parse(time.RFC3339Nano, b)
		if errA != nil || errB == nil && tb.After(ta) {
			return b
		}
		return a
	}
	changed := false
	for name, was := range current {
		r := restored[name]
		if r == nil {
			continue
		}
		before := *r
		r.UseCount, r.ViewCount = max(r.UseCount, was.UseCount), max(r.ViewCount, was.ViewCount)
		r.LastUsedAt, r.LastViewedAt = later(r.LastUsedAt, was.LastUsedAt), later(r.LastViewedAt, was.LastViewedAt)
		if r.FirstSeenAt == "" {
			r.FirstSeenAt = was.FirstSeenAt
		}
		r.Pinned, r.Locked = was.Pinned, was.Locked
		changed = changed || *r != before
	}
	return changed
}

// unarchive removes archived copies of names created after since when restored into the main tree.
func (s *Scope) unarchive(since time.Time, names ...string) bool {
	entries, err := os.ReadDir(s.ArchiveDir())
	if err != nil {
		return false
	}
	taken := false
	for _, e := range entries {
		of := false
		for _, name := range names {
			stamp, stamped := strings.CutPrefix(e.Name(), name+"-")
			of = of || e.Name() == name || stamped && len(stamp) == 14 && strings.Trim(stamp, "0123456789") == ""
		}
		if !of {
			continue
		}
		dir := filepath.Join(s.ArchiveDir(), e.Name())
		if info, err := os.Stat(dir); err == nil && info.IsDir() && info.ModTime().After(since) && os.RemoveAll(dir) == nil {
			taken = true
		}
	}
	return taken
}
