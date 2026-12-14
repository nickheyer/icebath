package app

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// DiffShown is the maximum number of diff lines shown when collapsed.
const DiffShown = 80

// Changed summarizes added and removed line counts in a diff (e.g. "+3 -1").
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

// Diff formats unified diff text into styled rows wrapped to width columns.
func Diff(text string, width int, look theme.Theme) []string {
	var out []string
	for _, file := range diff.Parse(text) {
		out = append(out, fileRows(file, width, look)...)
	}
	return out
}

// signGap is the column padding between a diff sign (+/-) and the line text.
const signGap = space.Lead - space.Mark

// signed formats and wraps a single diff line with its leading sign to fit width columns.
func signed(line string, width int, paint func(string, theme.Theme) string, look theme.Theme) []string {
	sign, text := line[:1], render.Clean(strings.Join(diff.Split(line[1:]), ""))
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

// fileRows formats the header, notes, and hunks of a single parsed diff file into styled rows.
func fileRows(file diff.File, width int, look theme.Theme) []string {
	var out []string
	add := func(rows ...string) {
		out = append(out, strings.Join(rows, "\n"))
	}
	from, to := render.CleanLine(file.From), render.CleanLine(file.To)
	switch {
	case to == "":
	case from == "":
		add(render.Heading(to, look))
	default:
		add(render.Heading(from+" → "+to, look))
	}
	for _, note := range file.Notes {
		note = render.CleanLine(note)
		if strings.HasPrefix(note, "#") {
			add(render.Heading(note, look))
			continue
		}
		add(render.Dim(note, look))
	}
	for _, hunk := range file.Hunks {
		if head := render.CleanLine(hunk.Head); head != "" {
			add(render.Warm(head, look))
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
