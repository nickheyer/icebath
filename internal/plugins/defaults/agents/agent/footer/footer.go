// The footer a turn's reply ends with when edits of files the model tried failed and were never made good, so the user sees that files
// they may believe changed did not
package footer

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Failed edits the footer lists at most, the rest counted
const listed = 10

// Characters of an error the footer shows of each failed edit
const previewChars = 180

// What a file was on disk: its version (fsx.Version), which its time, size, file and time of change make. A file changed again within the
// same tick of its clock may keep it, which leaves its failure in the footer: the user is told of an edit that may have been made good,
// never left unaware of one that was not
type Stat struct {
	Version string
}

// The first failure of an edit of one file in a turn
type Failure struct {
	// Tool that failed, such as write_file or patch
	Tool string
	// First line of its error, for the footer
	Preview string
	// The file as the record knows it whatever the call wrote: its path resolved and cleaned, case folded where the system folds it
	Identity string
	// What the file was on disk when the edit failed, nil for a file that was not there
	Stat *Stat
}

// Failed edits of one turn, by the path as the model wrote it, in the order they first failed: the first failure of each kept until a
// later success on the same file clears it
type Record struct {
	order  []string
	byPath map[string]Failure
}

// Keeps the failure of an edit of the path, unless one of it is kept already
func (r *Record) Failed(path string, failure Failure) {
	if r.byPath == nil {
		r.byPath = map[string]Failure{}
	}
	if _, kept := r.byPath[path]; kept {
		return
	}
	r.order = append(r.order, path)
	r.byPath[path] = failure
}

// Clears the failures of the files an edit made good, by their identities
func (r *Record) Landed(identities []string) {
	r.order = slices.DeleteFunc(r.order, func(path string) bool {
		if slices.Contains(identities, r.byPath[path].Identity) {
			delete(r.byPath, path)
			return true
		}
		return false
	})
}

// Failed edits kept
func (r *Record) Len() int { return len(r.order) }

// The paths of the failed edits, in the order they first failed
func (r *Record) Paths() []string { return slices.Clone(r.order) }

// Failure kept for the path
func (r *Record) Get(path string) (Failure, bool) {
	failure, ok := r.byPath[path]
	return failure, ok
}

// The failures whose file is on disk as it was when its edit failed: a file changed since was made good another way, such as by a
// command, and leaves the footer. Stat reads a file as it is now, nil for one that is not there
func (r *Record) Still(stat func(identity string) *Stat) *Record {
	out := &Record{}
	for _, path := range r.order {
		failure := r.byPath[path]
		if same(stat(failure.Identity), failure.Stat) {
			out.Failed(path, failure)
		}
	}
	return out
}

// Whether two looks at a file saw it as one: both found it the same, or neither found it
func same(a, b *Stat) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// What the file at the path is on disk now, nil when it is not there
func StatOf(path string) *Stat {
	version := fsx.Version(path)
	if version == "" {
		return nil
	}
	return &Stat{Version: version}
}

// One file however a call wrote it: the path with ~ for the home folder, made whole against the folder the call worked in, cleaned, and
// case folded on the systems whose file names fold
func Identity(path, folder, home string) string {
	switch {
	case path == "~":
		path = home
	case strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`):
		path = filepath.Join(home, path[2:])
	case !filepath.IsAbs(path) && folder != "":
		path = filepath.Join(folder, path)
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

// One line of a failed result for the footer: the error a JSON result names, otherwise its text, its spaces folded, cut at 180 characters
func Preview(result string) string {
	text := result
	if trimmed := strings.TrimSpace(result); strings.HasPrefix(trimmed, "{") {
		var body struct {
			Error any `json:"error"`
		}
		if json.Unmarshal([]byte(trimmed), &body) == nil {
			if said, ok := body.Error.(string); ok {
				text = said
			}
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > previewChars {
		text = string(runes[:previewChars-3]) + "..."
	}
	return text
}

// A path in text that a chat app could take for a file to send: a Unix, home or Windows path to a file with an extension, not already in
// code or part of an address
var barePath = regexp2.MustCompile(`(?<![/:\p{L}\p{N}_.` + "`" + `])(?:~/|/|[A-Za-z]:[/\\])(?:[\p{L}\p{N}_.\-]+[/\\])*[\p{L}\p{N}_.\-]+\.[\p{L}\p{N}_]+`)

// The text with every bare path in it as code, so a chat app never attaches the file a footer names
func Neutral(text string) string {
	if text == "" {
		return text
	}
	out, err := barePath.ReplaceFunc(text, func(m regexp2.Match) string { return "`" + m.String() + "`" }, -1, -1)
	if err != nil {
		return text
	}
	return out
}

// The footer of the failed edits, alpha's words: how many failed despite any wording above, then each file with the tool and its error, ten
// at most and how many more. Empty when none failed
func Text(failed *Record) string {
	if failed == nil || failed.Len() == 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("⚠️ File-mutation verifier: %d file edit(s) FAILED this turn despite any wording above that may suggest "+
		"otherwise. Run `git status` or `read_file` to confirm what actually landed.", failed.Len())}
	paths := failed.Paths()
	for _, path := range paths[:min(len(paths), listed)] {
		failure, _ := failed.Get(path)
		tool, preview := failure.Tool, strings.TrimSpace(failure.Preview)
		if tool == "" {
			tool = "patch"
		}
		if preview == "" {
			preview = "failed"
		}
		lines = append(lines, fmt.Sprintf("  • `%s` — [%s] %s", path, tool, preview))
	}
	if more := len(paths) - listed; more > 0 {
		lines = append(lines, fmt.Sprintf("  • ... and %d more", more))
	}
	return Neutral(strings.Join(lines, "\n"))
}
