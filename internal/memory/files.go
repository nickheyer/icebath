package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Target whose file the path is, false for any other file. The path names it once its links are followed, as a hard link to it, or written
// in other case on a file system that finds a name in any case, where a write to it lands in the target's file all the same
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

// Whether the file system that holds the path finds a name written in any case: the nearest folder of the path that is there, and that
// has a letter in its name, is found again under its name with the case of each letter turned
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

// Text with each upper case letter made lower case and each other letter upper case
func turnCase(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, text)
}

// Ops that turn the target's entries into those the text holds, the text read as the store reads its file: each entry gone a remove pinned
// to it, in the order the file holds them, then each new entry an add, in the order the text holds them. An entry the text changes is a
// remove of it and an add of what it became. None when the text holds the entries the file holds, whatever their order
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

// Why the store refused a change of the target's file, as the model reads it after a write of the whole file, or after a write the gate
// checked: what was wrong and what to do instead, ending in Nothing was written. Empty for a change it made
func (s *Store) Refused(target string, result Result) string {
	file := fileOf(s, target)
	var message string
	switch result.Problem {
	case Fine:
		return ""
	case Unreadable:
		message = file + " is there but could not be read, and writing it now could lose what it holds. Try again in a moment."
	case Invalid:
		message = "The change holds no entry to add to " + file + " or remove from it."
		if result.Detail != "operations" {
			message = fmt.Sprintf("Operation %d of the change has no usable %s.", result.At, result.Detail)
		}
	case Flagged:
		message = prompt.Refusal([]string{result.Detail}) + " The notes in " + file + " go into every prompt."
	case Full:
		message = fmt.Sprintf("That would put %s at %s of its %s characters. Remove or shorten entries to free at least %s characters, then "+
			"write it again.", file, strs.Thousands(result.Used), strs.Thousands(result.Limit), strs.Thousands(result.Used-result.Limit))
	case Emptying:
		message = "That would remove every entry in " + file + " at once. Keep at least one entry. The last entry left may be removed alone."
	case Stale:
		message = "An entry the change removes or edits changed in " + file + " since it was read. Read the file again and make the change " +
			"on what it holds now."
	default:
		message = "The entry the change edits is not in " + file + " as written. Read the file again and make the change on what it holds now."
	}
	return message + " Nothing was written."
}
