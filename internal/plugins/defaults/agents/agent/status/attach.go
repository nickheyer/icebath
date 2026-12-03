package status

import (
	"context"
	"errors"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/pdfpages"
)

// What a session attaches with the programs of this computer and what closes its replies, told in the full report: how images on the
// clipboard are read, how the pages of a PDF are attached, whether a reply lists the edits that failed and closes with a summary
type attaching struct{}

func (attaching) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	return []status.Section{
		{Name: status.Tools, Rows: []status.Row{clipboardRow(), pdfRow()}},
		{Name: status.Sessions, Rows: []status.Row{
			switched("Report failed edits", cfg.GetBool(agentconfig.FailedEdits), "Listed under the reply that ends a turn"),
			switched("Reply summary", cfg.GetBool(agentconfig.TurnSummary), "A line closes each reply in the terminal app"),
		}},
	}
}

// Row of a setting that is on or off, what it does said while it is on
func switched(label string, on bool, does string) status.Row {
	if !on {
		return status.Row{Label: label, Value: "Off", Mark: status.Off}
	}
	return status.Row{Label: label, Value: does, Mark: status.Good}
}

// How the pages of a PDF a session attaches go: as images poppler renders, or as their text where it is missing
func pdfRow() status.Row {
	if missing := pdfpages.Lacks(clipimage.Installed); missing != nil {
		return status.Row{Label: "PDF pages", Value: "As text, poppler is missing", Mark: status.Warn, Notes: []string{missing.Error() + " " +
			missing.Remedy()}}
	}
	return status.Row{Label: "PDF pages", Value: "As images rendered by poppler", Mark: status.Good}
}

// How the image on the clipboard of this computer is read: the program that reads it, the one missing, or that no desktop clipboard is
// reachable here
func clipboardRow() status.Row {
	row := status.Row{Label: "Clipboard images"}
	sys := clipimage.Here()
	err := clipimage.Blocker(sys, clipimage.Installed)
	if missing, lacks := errors.AsType[*clipimage.Missing](err); lacks {
		row.Value, row.Mark, row.Notes = missing.Program+" is missing", status.Warn, []string{missing.Error() + " " + missing.Remedy()}
		return row
	}
	if err != nil {
		row.Value, row.Mark, row.Notes = "No desktop clipboard here", status.Off, []string{err.Error()}
		return row
	}
	for _, program := range clipimage.Sources(sys) {
		if program == "osascript" || program == "powershell" || clipimage.Installed(program) {
			row.Value, row.Mark = "Read with "+program, status.Good
			return row
		}
	}
	row.Value, row.Mark = "No program reads them here", status.Warn
	return row
}
