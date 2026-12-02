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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File in the settings folder recording what an uninstall left behind, when that folder stayed
const recordName = "uninstall.json"

// What an uninstall left behind, for the doctor and the report of the installation to tell and to try again
type Record struct {
	At   time.Time `json:"at"`
	Mode Mode      `json:"mode"`
	Left []Left    `json:"left"`
	// File the program left to finish once icebath ended writes what it did, empty when there was none
	Later string `json:"later,omitempty"`
}

// One thing an uninstall did not remove though it should have, and why
type Left struct {
	Title   string   `json:"title"`
	Where   string   `json:"where"`
	Profile string   `json:"profile,omitempty"`
	Why     string   `json:"why"`
	Paths   []string `json:"paths,omitempty"`
	// It was handed to the program that finishes once icebath ended
	Later bool `json:"later,omitempty"`
}

func (u *Uninstall) recordPath() string {
	return filepath.Join(u.config.Dir(), recordName)
}

// The record of the last uninstall that left something behind, false when there is none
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

// Keeps the record, or removes it when nothing was left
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

// What the record of the last uninstall names that is still on this computer: a file or folder still there, or a leftover a registrant
// still finds. The record itself, false when there is none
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

// Removes again what the last uninstall left behind: the files and folders it names, and what a registrant still finds of the rest. What
// it did in a sentence; the record keeps what is still left, and goes once nothing is
func (u *Uninstall) Repair(ctx context.Context) (string, error) {
	record, remaining, ok := u.Remaining(ctx)
	if !ok {
		return "No uninstall left anything behind.", nil
	}
	found := u.Registry.Leftovers(ctx, u.config)
	var left []Left
	removed := 0
	for _, l := range remaining {
		err := u.again(ctx, l, found)
		if err != nil {
			l.Why = strs.Sentence(err.Error())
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
		return fmt.Sprintf("Removed the %s the last uninstall left behind.", strs.Count(removed, "thing")), nil
	}
	return fmt.Sprintf("Removed %s of what the last uninstall left behind. %s: %s", strs.Count(removed, "thing"),
		strs.Agreeing(len(left), "thing", "stays", "stay"), left[0].Why), nil
}

// Removes one thing the last uninstall left behind: its paths, or the leftover a registrant still finds of it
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
