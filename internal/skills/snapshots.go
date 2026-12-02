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

// The copies of the profile's skills tree the curator takes before it changes it, kept beside the blobs of the change log
func (s *Scope) Snapshots() snapshots.Store {
	return snapshots.Store{Dir: filepath.Join(s.Home(), ".curator_backups")}
}

// Takes a snapshot of the profile's skills tree for the reason, before the run of the id when one is named
func (s *Scope) Snapshot(reason, run string) (snapshots.Snapshot, error) {
	return s.Snapshots().Take(s.Dir(), reason, run, time.Now())
}

// Puts the snapshot of the id back: the whole skills tree, or the folder of one skill named by its folder below the tree. A snapshot of the
// tree as it stands is taken first, so the restore can be taken back too. The records of use are held while it goes: a whole tree brings
// back the records of the snapshot with what was used since and the pins and locks set since kept, a skill the restore brings back that
// went to the archive since leaves the archive, and each skill it brings back takes the state the snapshot's records give it, active when
// they give none. What was done, as a sentence a person reads
func (s *Scope) RestoreSnapshot(ctx context.Context, id, folder string) (string, error) {
	// The folder as the restore reads it, so "." and "/" stand for the whole tree here too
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
	safety, err := store.Take(s.Dir(), "Before putting back the snapshot "+id, "", time.Now())
	if err != nil && !errors.Is(err, snapshots.ErrNoTree) {
		return "", fmt.Errorf("A copy of the skills as they are now could not be taken first, so nothing was put back: %s.", pathError(err))
	}
	// A restore that put the snapshot back with some of what it replaced kept aside still finishes, and says where that is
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
	// The state each skill had when the snapshot was taken, from its records, which a skill it brings back takes again
	was := map[string]string{}
	var raw map[string]json.RawMessage
	// The records as the profile writes them, a byte order mark before them dropped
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
	said := fmt.Sprintf("Put the skills back as they were on %s.", when)
	switch {
	case !held:
		said = fmt.Sprintf("Took %s out, as the skills held nothing there on %s.", folder, when)
	case folder != "":
		said = fmt.Sprintf("Put %s back as it was on %s.", folder, when)
	}
	if len(revived) > 0 {
		said += " Back in use: " + strings.Join(sortedList(revived), ", ") + "."
	}
	if safety.ID != "" {
		said += " How they stood just before is kept as the snapshot " + safety.ID + ", which takes this back."
	}
	return said + stranded, nil
}

// Keeps in the records a restore brought back what happened since their snapshot and is no change to a skill: the uses and views, the
// first look of the curator, and the pins and locks the person set. Whether a record changed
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

// Takes out of the archive the copies of a skill archived after the time, which a restore brought back into the tree, found by the skill's
// name or its folder's, alone or with the time it was archived: whether one was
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
