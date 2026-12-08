package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	filestools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views shows a read's page folded, a write's content and check results, a patch's diff, and a search's hits folded. A read or search
// that was refused because it repeats an answered call shows that refusal.
func (views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: filestools.ReadFile, Line: readLine, Result: readResult, Fails: true},
		{Tool: filestools.WriteFile, Line: pathLine, Result: writeResult, Settings: []string{toolsconfig.InlineDiffs}},
		{Tool: filestools.Patch, Line: patchLine, Result: patchResult, Settings: []string{toolsconfig.InlineDiffs}},
		{Tool: filestools.SearchFiles, Line: searchLine, Result: searchResult, Fails: true},
	}
}

func arguments(call toolsapp.Call) map[string]any {
	var args map[string]any
	call.Args(&args)
	return args
}

// inline reports whether a window shows file changes as diffs, from the inline diffs setting, which is on unless it is set off. A toggle
// written as ${NAME} arrives as its variable's text, which is off when the server reads it as off.
func inline(call toolsapp.Call) bool {
	var held any
	yaml.Unmarshal([]byte(call.Settings[toolsconfig.InlineDiffs]), &held)
	on, err := cast.ToBoolE(held)
	return err != nil || held == nil || on
}

// The path, and the lines asked for or read when the read starts past the first
func readLine(call toolsapp.Call) string {
	args := arguments(call)
	path, _ := args["path"].(string)
	offset, ok := config.Whole(args["offset"])
	if !ok || offset <= 0 {
		return path
	}
	var total, next int
	if !call.Failed && call.Result != "" {
		var r struct {
			TotalLines int  `json:"total_lines"`
			NextOffset int  `json:"next_offset"`
			HexView    bool `json:"hex_view"`
		}
		if call.Decode(&r) && !r.HexView {
			total, next = r.TotalLines, r.NextOffset
		}
	}
	if limit, ok := config.Whole(args["limit"]); ok && limit > 0 {
		end := offset + limit - 1
		switch {
		case next > offset:
			end = min(end, next-1)
		case total > 0 && offset <= total:
			end = min(end, total)
		}
		if end <= offset {
			return fmt.Sprintf("%s, line %d", path, offset)
		}
		return fmt.Sprintf("%s, lines %d to %d", path, offset, end)
	}
	if next > offset {
		if next-1 == offset {
			return fmt.Sprintf("%s, line %d", path, offset)
		}
		return fmt.Sprintf("%s, lines %d to %d", path, offset, next-1)
	}
	if total > 0 && offset == total {
		return fmt.Sprintf("%s, line %d", path, offset)
	}
	return fmt.Sprintf("%s from line %d", path, offset)
}

// pathLine returns the written path. It reads only that argument, so the written content is skipped instead of copied.
func pathLine(call toolsapp.Call) string {
	var args struct {
		Path any `json:"path"`
	}
	call.Args(&args)
	path, _ := args.Path.(string)
	return path
}

// The path edited, or the files a V4A patch names
func patchLine(call toolsapp.Call) string {
	args := arguments(call)
	if path, _ := args["path"].(string); path != "" {
		return path
	}
	patch, _ := args["patch"].(string)
	var files []string
	for line := range strings.SplitSeq(patch, "\n") {
		for _, lead := range []string{"*** Update File:", "*** Add File:", "*** Delete File:", "*** Move File:"} {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), lead); ok {
				files = append(files, strings.TrimSpace(rest))
			}
		}
	}
	switch len(files) {
	case 0:
		return ""
	case 1:
		return files[0]
	}
	return files[0] + " and " + strs.Count(len(files)-1, "more file")
}

// searchLine returns the search target and type: text inside files, or files by name.
func searchLine(call toolsapp.Call) string {
	args := arguments(call)
	pattern, _ := args["pattern"].(string)
	line := "Text “" + pattern + "”"
	if target, _ := args["target"].(string); target == "files" || target == "find" {
		line = "Files named “" + pattern + "”"
	}
	if path, _ := args["path"].(string); path != "" && path != "." {
		line += " in " + path
	}
	return line
}

// rows returns the lines of text with its tabs expanded to cell tab stops.
func rows(text string) []string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(render.Untab(text), "\n")
}

// refusal is the refusal for a call that repeats an answered call. The model is told to stop, and the user sees only that it did not run again.
type refusal struct {
	Repeat bool `json:"guardrail_refusal"`
}

// readResult shows the read page folded, under a head with the line range and the total. A read without a file shows similar file names.
func readResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		refusal
		Content    string   `json:"content"`
		TotalLines int      `json:"total_lines"`
		FileSize   int64    `json:"file_size"`
		Truncated  bool     `json:"truncated"`
		NextOffset int      `json:"next_offset"`
		HexView    bool     `json:"hex_view"`
		IsImage    bool     `json:"is_image"`
		Document   bool     `json:"extracted_document"`
		Status     string   `json:"status"`
		Similar    []string `json:"similar_files"`
		Conflicts  int      `json:"conflict_blocks"`
		Hint       string   `json:"hint"`
	}
	if !call.Decode(&r) {
		return toolsapp.Failure(call, look)
	}
	switch {
	case r.Repeat:
		return &toolsapp.Shown{Head: render.Dim("Read again with nothing changed, so it was not read once more", look)}
	case call.Failed:
		shown := toolsapp.Failure(call, look)
		if len(r.Similar) > 0 {
			shown.Rows = append([]string{render.Dim("Files with similar names", look)}, r.Similar...)
			shown.Open = true
		}
		return shown
	case r.Status == "unchanged":
		return &toolsapp.Shown{Head: render.Dim("Unchanged since the last read", look)}
	case r.IsImage:
		return &toolsapp.Shown{Head: render.Dim("An image · "+render.Bytes(r.FileSize), look)}
	}
	lines := rows(r.Content)
	if len(lines) == 0 {
		// A read past the end of the file says how long it is, an empty file that it is empty
		return &toolsapp.Shown{Head: render.Dim(strs.Filled(r.Hint, "Empty"), look)}
	}
	unit := "line"
	if r.HexView {
		unit = "row"
	}
	head := strs.Count(len(lines), unit)
	if r.Truncated && r.TotalLines > len(lines) {
		head = fmt.Sprintf("%s of %d", head, r.TotalLines)
	}
	if r.Document {
		head += " of text from the document"
	}
	if r.HexView {
		head += " of bytes"
	}
	if r.NextOffset > 0 {
		head += fmt.Sprintf(" · The rest from %s %d", unit, r.NextOffset)
	}
	shown := &toolsapp.Shown{Head: render.Dim(head, look), Rows: lines}
	if r.Conflicts > 0 {
		shown.Rows = append(toolsapp.Notes(look, strs.Count(r.Conflicts, "merge conflict")+" in these lines"), shown.Rows...)
	}
	return shown
}

// lint returns a syntax check's result as a short tag, and the rows for its findings.
func lint(raw json.RawMessage, look theme.Theme) (string, []string) {
	var checked struct {
		Status string `json:"status"`
		Output string `json:"output"`
	}
	if json.Unmarshal(raw, &checked) != nil {
		return "", nil
	}
	switch checked.Status {
	case "ok":
		return render.Good("No syntax errors", look), nil
	case "error":
		var found []string
		for _, line := range toolsapp.Text(checked.Output) {
			found = append(found, render.Bad(line, look))
		}
		return render.Bad("Syntax errors", look), found
	}
	return "", nil
}

// writeResult shows a write's content folded, under a head with its size and check results.
func writeResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		BytesWritten int             `json:"bytes_written"`
		Lint         json.RawMessage `json:"lint"`
		Diagnostics  string          `json:"lsp_diagnostics"`
		Warning      string          `json:"_warning"`
	}
	if !call.Decode(&r) {
		return toolsapp.Failure(call, look)
	}
	content, _ := arguments(call)["content"].(string)
	lines := rows(content)
	parts := []string{render.Dim("Wrote "+strs.Count(len(lines), "line")+", "+strs.Size(float64(r.BytesWritten)), look)}
	tag, found := lint(r.Lint, look)
	if tag != "" {
		parts = append(parts, tag)
	}
	shown := &toolsapp.Shown{Head: strings.Join(parts, render.Dim(" · ", look)), Open: len(found) > 0}
	shown.Rows = append(toolsapp.Notes(look, r.Warning, r.Diagnostics), found...)
	if call.Display != "" && inline(call) {
		// The write's changes show as a diff against the replaced file, open like a patch's while short, and otherwise folded under its first
		// lines
		changed := toolsapp.Diff(call.Display, width, look)
		shown.Rows = append(shown.Rows, changed...)
		shown.Open = len(found) > 0 || len(changed) <= toolsapp.DiffShown
		shown.Keep = toolsapp.DiffShown
		return shown
	}
	shown.Rows = append(shown.Rows, lines...)
	return shown
}

// patchResult shows a patch's diff under a head counting what changed, with its file headers as one arrow line and its rows toned. With
// Inline diffs on it is open while it is short, otherwise folded under its first lines with a row that counts the rest.
func patchResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Success     bool            `json:"success"`
		NoChange    bool            `json:"no_change"`
		Note        string          `json:"note"`
		Diff        string          `json:"diff"`
		Lint        json.RawMessage `json:"lint"`
		Diagnostics string          `json:"lsp_diagnostics"`
		Warning     string          `json:"_warning"`
	}
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	if r.NoChange {
		return &toolsapp.Shown{Head: render.Dim("The patch was already in place", look)}
	}
	parts := []string{toolsapp.Changed(r.Diff, look)}
	tag, found := lint(r.Lint, look)
	if tag != "" {
		parts = append(parts, tag)
	}
	// With Inline diffs off the diff stays under its head. With it on, a long diff is folded under its first lines
	changed := toolsapp.Diff(r.Diff, width, look)
	shown := &toolsapp.Shown{Head: strings.Join(parts, render.Dim(" · ", look)), Open: inline(call) && len(changed) <= toolsapp.DiffShown || len(found) > 0}
	if inline(call) {
		shown.Keep = toolsapp.DiffShown
	}
	shown.Rows = append(append(toolsapp.Notes(look, r.Warning, r.Note, r.Diagnostics), found...), changed...)
	return shown
}

// searchResult shows a search's findings folded, under a head with their count. A search that repeats the previous one shows the refusal.
func searchResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		refusal
		Total   int               `json:"total_count"`
		Text    string            `json:"matches_text"`
		Matches []json.RawMessage `json:"matches"`
		Files   []string          `json:"files"`
		Counts  map[string]int    `json:"counts"`
		Lower   bool              `json:"total_count_is_lower_bound"`
		Warning string            `json:"warning"`
		Omitted string            `json:"_omitted"`
	}
	if !call.Decode(&r) {
		return toolsapp.Failure(call, look)
	}
	switch {
	case r.Repeat:
		return &toolsapp.Shown{Head: render.Dim("The same search as before, so it was not run again", look)}
	case call.Failed:
		return toolsapp.Failure(call, look)
	}
	shown := &toolsapp.Shown{}
	more := ""
	if r.Lower {
		more = " or more"
	}
	switch {
	case r.Text != "":
		shown.Head = strs.Count(r.Total, "match") + more + " found"
		shown.Rows = rows(r.Text)
	case len(r.Matches) > 0:
		shown.Head = strs.Count(r.Total, "match") + more + " found"
		for _, raw := range r.Matches {
			var m struct {
				Path    string `json:"path"`
				Line    int    `json:"line"`
				Content string `json:"content"`
			}
			json.Unmarshal(raw, &m)
			shown.Rows = append(shown.Rows, render.Untab(fmt.Sprintf("%s:%d: %s", m.Path, m.Line, m.Content)))
		}
	case len(r.Files) > 0:
		shown.Head = strs.Count(r.Total, "file") + more + " found"
		shown.Rows = r.Files
	case len(r.Counts) > 0:
		shown.Head = strs.Count(r.Total, "match") + " in " + strs.Count(len(r.Counts), "file")
		for _, path := range slices.Sorted(maps.Keys(r.Counts)) {
			shown.Rows = append(shown.Rows, fmt.Sprintf("%s: %d", path, r.Counts[path]))
		}
	default:
		shown.Head = "Nothing found"
	}
	shown.Head = render.Dim(shown.Head, look)
	shown.Rows = append(toolsapp.Notes(look, r.Warning, r.Omitted), shown.Rows...)
	return shown
}
