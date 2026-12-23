package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools"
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

// hexRead is the JSON payload read_file returns for a binary file read as hex rows of 16 bytes.
type hexRead struct {
	Content        string `json:"content"`
	TotalLines     int    `json:"total_lines"`
	FileSize       int64  `json:"file_size"`
	Truncated      bool   `json:"truncated"`
	HexView        bool   `json:"hex_view"`
	BinaryType     string `json:"binary_type,omitempty"`
	Hint           string `json:"hint,omitempty"`
	TruncatedBy    string `json:"truncated_by,omitempty"`
	NextOffset     int    `json:"next_offset,omitempty"`
	TruncatedLines bool   `json:"truncated_lines,omitempty"`
}

// documentRead is the JSON payload read_file returns for the text extracted from a document such as a PDF or an office file.
type documentRead struct {
	Content           string `json:"content"`
	TotalLines        int    `json:"total_lines"`
	FileSize          int64  `json:"file_size"`
	Truncated         bool   `json:"truncated"`
	ExtractedDocument bool   `json:"extracted_document"`
	Hint              string `json:"hint,omitempty"`
	TruncatedBy       string `json:"truncated_by,omitempty"`
	NextOffset        int    `json:"next_offset,omitempty"`
	TruncatedLines    bool   `json:"truncated_lines,omitempty"`
}

// unchangedRead is the JSON payload read_file returns, without the content, for a region the session already read and that did not
// change since.
type unchangedRead struct {
	Status          string `json:"status"`
	Message         string `json:"message"`
	Path            string `json:"path"`
	Dedup           bool   `json:"dedup"`
	ContentReturned bool   `json:"content_returned"`
}

// readReturns is the shape of a read_file result: a page of a text file or what a binary or image file is (readResult), hex rows of a
// binary file, the text of a document, the answer to a read of an unchanged region, or the note on a special file that was not read.
func readReturns() map[string]any {
	return map[string]any{"anyOf": []any{tools.Shape(readResult{}), tools.Shape(hexRead{}), tools.Shape(documentRead{}),
		tools.Shape(unchangedRead{}), tools.Returned("A special file, such as a pipe or a device, that was not read.", []string{"success", "note"},
			map[string]any{
				"success": tools.Property("boolean", "False: the file was not read."),
				"note":    tools.Property("string", "What the file is and why it was not read."),
			})}}
}

// writeReturns is the shape of a write_file or patch result: the file change (file), or a change to a memory file or a skill the
// memory store or the skill guard saved or staged for review.
func writeReturns(file map[string]any) map[string]any {
	return map[string]any{"anyOf": []any{file, tools.Returned("A change to a memory file or a skill.", []string{"success"}, map[string]any{
		"success":    tools.Property("boolean", "True when the change was taken."),
		"message":    tools.Property("string", "What was done with the change."),
		"staged":     tools.Property("boolean", "True when the change waits for review in /memory pending, or /skills pending for a skill."),
		"pending_id": tools.Property("string", "ID of the staged change."),
	})}}
}

// searchReturns is the shape of a search_files result, as searchResult.json writes it.
func searchReturns() map[string]any {
	found := tools.Returned("", []string{"path", "line", "content"}, map[string]any{
		"path":    tools.Property("string", "File of the match."),
		"line":    tools.Property("integer", "Line number of the match."),
		"content": tools.Property("string", "The matching line."),
	})
	return tools.Returned("", []string{"total_count"}, map[string]any{
		"total_count":                tools.Property("integer", "Matches found, a lower bound when truncated is true."),
		"matches_format":             tools.Property("string", "How matches_text lays the matches out."),
		"matches_text":               tools.Property("string", "The matches grouped by file, when they are many."),
		"matches":                    map[string]any{"type": "array", "items": found, "description": "The matches, when they are few."},
		"files":                      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Files found by name."},
		"counts":                     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}, "description": "Matches per file."},
		"truncated":                  tools.Property("boolean", "True when more matches exist than the result holds."),
		"total_count_is_lower_bound": tools.Property("boolean", "True when total_count counts only what was searched before stopping."),
		"limit_reason":               tools.Property("string", "Why the search stopped early."),
		"warning":                    tools.Property("string", "Warning about the search."),
		"error":                      tools.Property("string", "Why part of the search failed."),
		"_omitted":                   tools.Property("string", "How many results were left out for naming secret-bearing files."),
		"_warning":                   tools.Property("string", "Note about a search repeated without change."),
		"_hint":                      tools.Property("string", "How to see more results."),
	})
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
