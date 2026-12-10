package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// failure builds a JSON error response bounded by the error character budget, appending extra key-value pairs.
func failure(message string, extra ...any) string {
	var b bytes.Buffer
	b.WriteString(`{"error":`)
	b.WriteString(tools.JSON(tools.BoundError(message)))
	for i := 0; i+1 < len(extra); i += 2 {
		b.WriteString("," + tools.JSON(extra[i]) + ":" + tools.JSON(extra[i+1]))
	}
	b.WriteString("}")
	return b.String()
}

func runes(s string) int { return utf8.RuneCountInString(s) }

// readResult represents the JSON payload returned by read_file.
type readResult struct {
	Content        string   `json:"content"`
	TotalLines     int      `json:"total_lines"`
	FileSize       int64    `json:"file_size"`
	Truncated      bool     `json:"truncated"`
	TruncatedLines bool     `json:"truncated_lines,omitempty"`
	Hint           string   `json:"hint,omitempty"`
	IsBinary       bool     `json:"is_binary"`
	IsImage        bool     `json:"is_image"`
	Error          string   `json:"error,omitempty"`
	NotFound       bool     `json:"not_found"`
	SimilarFiles   []string `json:"similar_files,omitempty"`
	Expired        bool     `json:"expired,omitempty"`
	TruncatedBy    string   `json:"truncated_by,omitempty"`
	NextOffset     int      `json:"next_offset,omitempty"`
	ConflictBlocks int      `json:"conflict_blocks,omitempty"`
	Note           string   `json:"_hint,omitempty"`
	Warning        string   `json:"_warning,omitempty"`

	// File header matched a supported extractable document format.
	document bool
	// Raw binary bytes and exact SHA-256 digest for raw reads.
	data   []byte
	sha256 string
	// File metadata and digest captured during a native read.
	version *fileVersion
}

// lintResult represents post-write syntax check output.
type lintResult struct {
	ok      bool
	skipped bool
	output  string
	message string
}

func (l *lintResult) MarshalJSON() ([]byte, error) {
	if l.skipped {
		return json.Marshal(struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}{"skipped", l.message})
	}
	status := "error"
	if l.ok {
		status = "ok"
	}
	return json.Marshal(struct {
		Status  string `json:"status"`
		Output  string `json:"output"`
		Message string `json:"message,omitempty"`
	}{status, l.output, l.message})
}

// writeResult represents the JSON payload returned by write_file.
type writeResult struct {
	BytesWritten   int         `json:"bytes_written"`
	DirsCreated    bool        `json:"dirs_created"`
	Verified       *bool       `json:"verified,omitempty"`
	Lint           *lintResult `json:"lint,omitempty"`
	LSPDiagnostics string      `json:"lsp_diagnostics,omitempty"`
	Error          string      `json:"error,omitempty"`
	Warning        string      `json:"_warning,omitempty"`
	Hint           string      `json:"hint,omitempty"`
	ResolvedPath   string      `json:"resolved_path,omitempty"`
	FilesModified  []string    `json:"files_modified,omitempty"`

	// SHA-256 digest of written bytes, or "" if unavailable.
	sha256 string
}

// patchWrite records the pre- and post-edit SHA-256 digests for a file modified by a patch.
type patchWrite struct {
	path         string
	read         string
	readKnown    bool
	written      string
	writtenKnown bool
}

// patchResult represents the JSON payload returned by patch.
type patchResult struct {
	Success        bool     `json:"success"`
	NoChange       bool     `json:"no_change,omitempty"`
	Note           string   `json:"note,omitempty"`
	Diff           string   `json:"diff,omitempty"`
	FilesModified  []string `json:"files_modified,omitempty"`
	FilesCreated   []string `json:"files_created,omitempty"`
	FilesDeleted   []string `json:"files_deleted,omitempty"`
	Lint           any      `json:"lint,omitempty"`
	LSPDiagnostics string   `json:"lsp_diagnostics,omitempty"`
	Error          string   `json:"error,omitempty"`
	Warning        string   `json:"_warning,omitempty"`
	ResolvedPath   string   `json:"resolved_path,omitempty"`
	Hint           string   `json:"_hint,omitempty"`

	writes []patchWrite
}

// match represents a single content search hit.
type match struct {
	Path    string
	Line    string
	Content string
}

// count stores the match count for a single file.
type count struct {
	path string
	n    int
}

// counts preserves per-file match counts in discovery order.
type counts []count

func (c counts) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("{")
	for i, entry := range c {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(tools.JSON(entry.path) + ":" + strconv.Itoa(entry.n))
	}
	b.WriteString("}")
	return b.Bytes(), nil
}

// set updates path's match count in place or appends a new entry.
func (c *counts) set(path string, n int) {
	for i := range *c {
		if (*c)[i].path == path {
			(*c)[i].n = n
			return
		}
	}
	*c = append(*c, count{path, n})
}

// searchResult collects matches, filenames, counts, and warnings from search_files.
type searchResult struct {
	matches     []match
	files       []string
	counts      counts
	total       int
	truncated   bool
	limitReason string
	warning     string
	err         string
	// Unreadable paths omitted during search and count of omitted diagnostic lines.
	skipped        []string
	skippedOmitted int
}

// groupFrom switches search output from a flat match list to path-grouped text at 5 or more matches.
const groupFrom = 5

// json serializes searchResult with optional extra key-value fields.
func (r *searchResult) json(extra ...string) string {
	var b bytes.Buffer
	b.WriteString(`{"total_count":` + strconv.Itoa(r.total))
	if len(r.matches) >= groupFrom {
		var lines []string
		current := ""
		for i, m := range r.matches {
			if i == 0 || m.Path != current {
				lines = append(lines, m.Path)
				current = m.Path
			}
			lines = append(lines, "  "+m.Line+": "+strings.TrimRightFunc(m.Content, unicode.IsSpace))
		}
		b.WriteString(`,"matches_format":` + tools.JSON("path-grouped: each file path on its own line, followed by indented '<line>: <content>' rows for "+
			"matches in that file"))
		b.WriteString(`,"matches_text":` + tools.JSON(strings.Join(lines, "\n")))
	} else if len(r.matches) > 0 {
		b.WriteString(`,"matches":[`)
		for i, m := range r.matches {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`{"path":` + tools.JSON(m.Path) + `,"line":` + m.Line + `,"content":` + tools.JSON(m.Content) + `}`)
		}
		b.WriteString("]")
	}
	if len(r.files) > 0 {
		b.WriteString(`,"files":` + tools.JSON(r.files))
	}
	if len(r.counts) > 0 {
		raw, _ := r.counts.MarshalJSON()
		b.WriteString(`,"counts":` + string(raw))
	}
	if r.truncated {
		b.WriteString(`,"truncated":true,"total_count_is_lower_bound":true`)
	}
	for _, kv := range [][2]string{{"limit_reason", r.limitReason}, {"warning", r.warning}, {"error", r.err}} {
		if kv[1] != "" {
			b.WriteString("," + tools.JSON(kv[0]) + ":" + tools.JSON(kv[1]))
		}
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] != "" {
			b.WriteString("," + tools.JSON(extra[i]) + ":" + tools.JSON(extra[i+1]))
		}
	}
	b.WriteString("}")
	return b.String()
}

// result marshals v to JSON without HTML escaping.
func result(v any) string { return tools.JSON(v) }

// asciiJSON marshals v to JSON with all non-ASCII runes escaped as \uXXXX.
func asciiJSON(v any) string {
	var b strings.Builder
	for _, r := range result(v) {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			b.WriteString(fmt.Sprintf(`\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff)))
		default:
			b.WriteString(fmt.Sprintf(`\u%04x`, r))
		}
	}
	return b.String()
}
