package uninstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// recordName is the file in the settings directory that tracks items left behind by an uninstall.
const recordName = "uninstall.json"

// Record stores items left behind by an uninstall for doctor and status reporting.
type Record struct {
	At   time.Time `json:"at"`
	Mode Mode      `json:"mode"`
	Left []Left    `json:"left"`
	// Later is the post-exit cleanup log path, if a cleanup helper ran.
	Later string `json:"later,omitempty"`
}

// Left describes one item that an uninstall failed to remove.
type Left struct {
	Title   string   `json:"title"`
	Where   string   `json:"where"`
	Profile string   `json:"profile,omitempty"`
	Why     string   `json:"why"`
	Paths   []string `json:"paths,omitempty"`
	// Later is true when the item is scheduled for post-exit cleanup.
	Later bool `json:"later,omitempty"`
}

func (u *Uninstall) recordPath() string {
	return filepath.Join(u.config.Dir(), recordName)
}

// Record loads the most recent uninstall record, or returns false if unavailable.
func (u *Uninstall) Record() (Record, bool) {
	data, err := os.ReadFile(u.recordPath())
	if err != nil {
		return Record{}, false
	}
	var record Record
	if json.Unmarshal(data, &record) != nil {
		return Record{}, false
	}
	return record, true
}

// keep writes the record, or deletes it when no items remain.
func (u *Uninstall) keep(record Record) error {
	if len(record.Left) == 0 {
		return gone(os.Remove(u.recordPath()))
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(u.recordPath(), data, 0o600)
}

// Remaining returns the last uninstall record and the recorded items that still exist on disk or via registrants.
func (u *Uninstall) Remaining(ctx context.Context) (Record, []Left, bool) {
	record, ok := u.Record()
	if !ok {
		return Record{}, nil, false
	}
	var found []Leftover
	looked := false
	var out []Left
	for _, left := range record.Left {
		if len(left.Paths) > 0 {
			if slices.ContainsFunc(left.Paths, fsx.Lexists) {
				out = append(out, left)
			}
			continue
		}
		if !looked {
			found, looked = u.Registry.Leftovers(ctx, u.config), true
		}
		if slices.ContainsFunc(found, func(l Leftover) bool { return l.Title == left.Title && l.Where == left.Where }) {
			out = append(out, left)
		}
	}
	return record, out, true
}

// Repair retries removing items left behind by the last uninstall and updates the record.
func (u *Uninstall) Repair(ctx context.Context) (string, error) {
	record, remaining, ok := u.Remaining(ctx)
	if !ok || len(remaining) == 0 {
		return "No leftover items remain from the last uninstall.", nil
	}
	found := u.Registry.Leftovers(ctx, u.config)
	var left []Left
	removed := 0
	for _, l := range remaining {
		err := u.again(ctx, l, found)
		if err != nil {
			l.Why, l.Later = strs.Full(err.Error()), false
			left = append(left, l)
			continue
		}
		removed++
	}
	record.Left, record.Later = left, ""
	if err := u.keep(record); err != nil {
		return "", err
	}
	if len(left) == 0 {
		return fmt.Sprintf("Removed %s left by the last uninstall.", strs.Count(removed, "item")), nil
	}
	first := Leftover{Title: left[0].Title, Where: left[0].Where}
	return fmt.Sprintf("Removed %d of %s left by the last uninstall. Failed to remove %s: %s", removed, strs.Count(len(remaining), "item"),
		shown(first), left[0].Why), nil
}

// again retries removing one leftover item by its recorded paths and matching registrant entry.
func (u *Uninstall) again(ctx context.Context, left Left, found []Leftover) error {
	paths := left.Paths
	at := slices.IndexFunc(found, func(l Leftover) bool { return l.Title == left.Title && l.Where == left.Where })
	if at >= 0 {
		leftover := found[at]
		if leftover.Kept != "" {
			return errors.New(leftover.Kept)
		}
		if leftover.Remove != nil {
			if err := leftover.Remove(ctx); err != nil {
				return err
			}
		}
		paths = append(slices.Clone(paths), leftover.Paths...)
	}
	var errs []error
	for _, path := range paths {
		if err := removePath(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		prune(path)
	}
	return errors.Join(errs...)
}
