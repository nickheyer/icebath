// Package footer tracks unresolved file-edit failures within a turn and renders a summary footer.
package footer

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Stat captures a file's disk version (fsx.Version) to detect out-of-band modifications.
// Same-tick modifications retain the failure in the footer rather than silently dropping an unresolved error.
type Stat struct {
	Version string
}

// Failure records the first edit failure for a file within a turn.
type Failure struct {
	// Tool that failed (e.g., write_file or patch).
	Tool string
	// First-line error summary shown in the footer.
	Preview string
	// Normalized file path used to match subsequent edits.
	Identity string
	// Disk version when the edit failed, or nil if the file did not exist.
	Stat *Stat
}

// Record stores failed file edits within a turn in first-failure order until cleared by a later success.
type Record struct {
	order  []string
	byPath map[string]Failure
}

// Failed records an edit failure for path unless path already has an earlier failure.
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

// Landed removes failures with a normalized identity matching any entry in identities.
func (r *Record) Landed(identities []string) {
	r.order = slices.DeleteFunc(r.order, func(path string) bool {
		if slices.Contains(identities, r.byPath[path].Identity) {
			delete(r.byPath, path)
			return true
		}
		return false
	})
}

// Len returns the number of recorded failed edits.
func (r *Record) Len() int { return len(r.order) }

// Paths returns failed file paths in first-failure order.
func (r *Record) Paths() []string { return slices.Clone(r.order) }

// Get returns the recorded failure for path.
func (r *Record) Get(path string) (Failure, bool) {
	failure, ok := r.byPath[path]
	return failure, ok
}

// Still returns a Record containing only failures for files that remain unchanged on disk relative to stat.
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

// same reports whether two Stat snapshots match (or are both nil).
func same(a, b *Stat) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// StatOf returns the current Stat for path, or nil if the file does not exist.
func StatOf(path string) *Stat {
	version := fsx.Version(path)
	if version == "" {
		return nil
	}
	return &Stat{Version: version}
}

// Identity normalizes path against folder and home, folding case on case-insensitive operating systems.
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

// Preview extracts a single-line error summary from a tool result string or JSON payload.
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
	return strings.Join(strings.Fields(text), " ")
}

// barePath matches unquoted filesystem paths with extensions that chat clients might auto-attach, compiled on first use.
var barePath = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`(?<![/:\p{L}\p{N}_.` + "`" + `])(?:~/|/|[A-Za-z]:[/\\])(?:[\p{L}\p{N}_.\-]+[/\\])*[\p{L}\p{N}_.\-]+\.[\p{L}\p{N}_]+`)
})

// Neutral wraps bare file paths in backticks so chat apps do not auto-attach them.
func Neutral(text string) string {
	if text == "" {
		return text
	}
	out, err := barePath().ReplaceFunc(text, func(m regexp2.Match) string { return "`" + m.String() + "`" }, -1, -1)
	if err != nil {
		return text
	}
	return out
}

// Text formats the unresolved failed-edit footer, or returns "" if empty.
func Text(failed *Record) string {
	if failed == nil || failed.Len() == 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("File-mutation verifier: %s FAILED this turn despite any wording above that may suggest otherwise. "+
		"Run `git status` or `read_file` to confirm what actually landed.", strs.Count(failed.Len(), "file edit"))}
	paths := failed.Paths()
	for _, path := range paths {
		failure, _ := failed.Get(path)
		tool, preview := failure.Tool, strings.TrimSpace(failure.Preview)
		if tool == "" {
			tool = "patch"
		}
		if preview == "" {
			preview = "failed"
		}
		lines = append(lines, fmt.Sprintf("- `%s`: [%s] %s", path, tool, preview))
	}
	return Neutral(strings.Join(lines, "\n"))
}
