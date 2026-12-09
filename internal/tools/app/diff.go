package app

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// DiffShown is the number of a diff's lines that show while the fold over them is folded, followed by a row that counts the rest and opens
// the fold. The open fold shows every line.
const DiffShown = 80

// Changed counts the lines that a diff adds and removes, and returns the counts as +3 -1 with each count in its tone.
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

// Diff returns every diff line as a row, width columns wide: a long line's wrapped rows are joined by line breaks under its text, so a fold
// counts the diff's lines. Each row is painted once.
func Diff(text string, width int, look theme.Theme) []string {
	var out []string
	for _, file := range diff.Parse(text) {
		out = append(out, fileRows(file, width, look)...)
	}
	return out
}

// signGap is the number of blank columns between a diff line's sign and its text: the blank after a mark in the mark column.
const signGap = space.Lead - space.Mark

// signed returns a diff line's rows width columns wide: its sign, signGap blanks and its text, wrapped under the text, each row painted in
// the line's tone. A width too narrow for a column of text past the sign and its blank wraps the line whole from its first column.
func signed(line string, width int, paint func(string, theme.Theme) string, look theme.Theme) []string {
	sign, text := line[:1], render.Untab(strings.Join(diff.Split(line[1:]), ""))
	room := width - space.Mark - signGap
	if room < 1 {
		var rows []string
		for _, part := range strings.Split(render.Wrap(sign+strings.Repeat(" ", signGap)+text, max(width, 1)), "\n") {
			rows = append(rows, paint(part, look))
		}
		return rows
	}
	parts := strings.Split(render.Wrap(text, room), "\n")
	rows := make([]string, len(parts))
	for i, part := range parts {
		if i == 0 {
			rows[i] = paint(sign+strings.Repeat(" ", signGap)+part, look)
			continue
		}
		rows[i] = paint(strings.Repeat(" ", space.Mark+signGap)+part, look)
	}
	return rows
}

// fileRows returns one file's diff rows, width columns wide, one for each line: the file names as one arrow line, the file's notes, hunk
// heads in the accent, added and removed lines in their tones with each line's sign in its own column, and a mark after a line that ends
// its file without a line end.
func fileRows(file diff.File, width int, look theme.Theme) []string {
	var out []string
	add := func(rows ...string) {
		out = append(out, strings.Join(rows, "\n"))
	}
	switch {
	case file.To == "":
	case file.From == "":
		add(render.Heading(file.To, look))
	default:
		add(render.Heading(file.From+" → "+file.To, look))
	}
	for _, note := range file.Notes {
		if strings.HasPrefix(note, "#") {
			add(render.Heading(note, look))
			continue
		}
		add(render.Dim(note, look))
	}
	for _, hunk := range file.Hunks {
		if hunk.Head != "" {
			add(render.Warm(hunk.Head, look))
		}
		for _, line := range hunk.Lines {
			switch line[0] {
			case '+':
				add(signed(line, width, render.Good, look)...)
			case '-':
				add(signed(line, width, render.Bad, look)...)
			default:
				add(signed(line, width, render.Dim, look)...)
			}
			if !diff.Ends(line) {
				add(render.Dim(diff.NoNewline, look))
			}
		}
	}
	return out
}
