package app

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Most files and lines of a diff shown before the rest is counted
const (
	diffFiles = 6
	diffLines = 80
)

// Lines a diff adds and removes, as +3 -1 in their tones
func Changed(text string, look theme.Theme) string {
	added, removed := 0, 0
	for _, file := range diff.Parse(text) {
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Lines {
				switch line[0] {
				case '+':
					added++
				case '-':
					removed++
				}
			}
		}
	}
	return render.Good(fmt.Sprintf("+%d", added), look) + " " + render.Bad(fmt.Sprintf("-%d", removed), look)
}

// Rows of a diff, at most six files and 80 lines of it, the rest counted in a last row; only the rows shown are painted
func Diff(text string, look theme.Theme) []string {
	var out []string
	omittedFiles, omittedLines := 0, 0
	all := diff.Parse(text)
	for i, file := range all {
		count, left := rowCount(file), diffLines-len(out)
		if i >= diffFiles || left <= 0 {
			omittedFiles++
			omittedLines += count
			continue
		}
		out = append(out, fileRows(file, look, left)...)
		if count <= left {
			continue
		}
		omittedLines += count - left
		omittedFiles += 1 + len(all) - i - 1
		for _, rest := range all[i+1:] {
			omittedLines += rowCount(rest)
		}
		break
	}
	if omittedFiles > 0 || omittedLines > 0 {
		summary := strs.Count(omittedLines, "more line") + " not shown"
		if omittedFiles > 0 {
			summary = strs.Count(omittedLines, "more line") + " in " + strs.Count(omittedFiles, "more file") + " not shown"
		}
		out = append(out, render.Dim(summary, look))
	}
	return out
}

// Rows of the diff of one file, at most limit of them painted: its names as one arrow line, what is said of it beside its lines, hunk heads
// in the accent, added and removed lines in their tones, and a line that ends its file without a line end marked as such
func fileRows(file diff.File, look theme.Theme, limit int) []string {
	if limit <= 0 {
		return nil
	}
	out := make([]string, 0, min(limit, rowCount(file)))
	switch {
	case file.To == "":
	case file.From == "":
		out = append(out, render.Heading(file.To, look))
	default:
		out = append(out, render.Heading(file.From+" → "+file.To, look))
	}
	for _, note := range file.Notes {
		if len(out) >= limit {
			return out
		}
		if strings.HasPrefix(note, "#") {
			out = append(out, render.Heading(note, look))
			continue
		}
		out = append(out, render.Dim(note, look))
	}
	for _, hunk := range file.Hunks {
		if hunk.Head != "" {
			if len(out) >= limit {
				return out
			}
			out = append(out, render.Warm(hunk.Head, look))
		}
		for _, line := range hunk.Lines {
			if len(out) >= limit {
				return out
			}
			row := strings.ReplaceAll(strings.Join(diff.Split(line), ""), "\t", "    ")
			switch line[0] {
			case '+':
				out = append(out, render.Good(row, look))
			case '-':
				out = append(out, render.Bad(row, look))
			default:
				out = append(out, render.Dim(row, look))
			}
			if !diff.Ends(line) {
				if len(out) >= limit {
					return out
				}
				out = append(out, render.Dim(diff.NoNewline, look))
			}
		}
	}
	return out
}

// How many rows the diff of one file takes, counted without painting them
func rowCount(file diff.File) int {
	n := len(file.Notes)
	if file.To != "" {
		n++
	}
	for _, hunk := range file.Hunks {
		if hunk.Head != "" {
			n++
		}
		for _, line := range hunk.Lines {
			n++
			if !diff.Ends(line) {
				n++
			}
		}
	}
	return n
}
