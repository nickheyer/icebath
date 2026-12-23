package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TargetOf returns the memory target matching path (via resolved path, hard link, or case-insensitive filesystem match), or false.
func (s *Store) TargetOf(path string) (string, bool) {
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	resolved := fsx.Resolved(path)
	held, heldErr := os.Stat(resolved)
	for _, target := range Targets() {
		file := fsx.Resolved(s.Path(target))
		if resolved == file {
			return target, true
		}
		if heldErr == nil {
			if info, err := os.Stat(file); err == nil && os.SameFile(held, info) {
				return target, true
			}
		}
		if strings.EqualFold(resolved, file) && caseless(file) {
			return target, true
		}
	}
	return "", false
}

// caseless reports whether the filesystem containing path is case-insensitive by probing the nearest existing ancestor directory.
func caseless(path string) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			if turned := filepath.Join(filepath.Dir(dir), turnCase(filepath.Base(dir))); turned != dir {
				other, err := os.Stat(turned)
				return err == nil && os.SameFile(info, other)
			}
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// turnCase swaps the case of every letter in text.
func turnCase(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, text)
}

// OpsTo computes the remove and add operations needed to update target's entries to match text, ignoring order.
func (s *Store) OpsTo(target, text string) []Op {
	wanted := strs.Unique(Parse(unified(text)))
	current := s.Entries(target)
	var ops []Op
	for _, entry := range current {
		if !slices.Contains(wanted, entry) {
			ops = append(ops, Op{Action: OpRemove, Old: entry, Pinned: entry})
		}
	}
	for _, entry := range wanted {
		if !slices.Contains(current, entry) {
			ops = append(ops, Op{Action: OpAdd, Content: entry})
		}
	}
	return ops
}

// Refused formats an actionable error message for a rejected target update, or "" if result succeeded.
func (s *Store) Refused(target string, result Result) string {
	file := fileOf(s, target)
	var message string
	switch result.Problem {
	case Fine:
		return ""
	case Unreadable:
		message = file + " exists but could not be read, and overwriting it could lose existing data. Try again in a moment."
	case Invalid:
		message = "The change contains no entries to add to or remove from " + file + "."
		if result.Detail != "operations" {
			message = fmt.Sprintf("Operation %d is missing a usable %s.", result.At, result.Detail)
		}
	case Flagged:
		message = prompt.Refusal([]string{result.Detail}) + " Notes in " + file + " are injected into every prompt."
	case Full:
		message = fmt.Sprintf("That would put %s at %s of its %s characters. Remove or shorten entries to free at least %s characters, then "+
			"write it again.", file, strs.Thousands(result.Used), strs.Thousands(result.Limit), strs.Thousands(result.Used-result.Limit))
	case Emptying:
		message = "That would remove every entry in " + file + " at once. Keep at least one entry, or remove a single remaining entry separately."
	case Stale:
		message = "An entry targeted for removal or editing in " + file + " changed since it was read. Read the file again and apply the change " +
			"to the current contents."
	default:
		message = "The target entry is not in " + file + " as written. Read the file again and apply the change to the current contents."
	}
	return message + " Nothing was written."
}
