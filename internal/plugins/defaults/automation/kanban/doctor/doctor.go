package doctor

import (
	"cmp"
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	boards *board.Boards
}

func Register(registry *doctor.Registry, boards *board.Boards) {
	registry.Register(checks{boards: boards})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "kanban.boards", Title: "Boards", Area: doctor.AreaAutomation, Order: 40, Limit: 2 * time.Minute, Run: c.files}}
}

// Whether the file of each board is whole, checked without changing it: damage to its indexes alone is mended on repair, a copy kept aside
// first; other damage asks for the backup. A board on a shared file system is said too, as its file is not safe there
func (c checks) files(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	boards, err := c.boards.List(false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The boards can't be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Fix or move away the list of boards in the kanban folder of icebath."}}, nil
	}
	var out []doctor.Finding
	whole := 0
	for _, b := range boards {
		name, slug := cmp.Or(b.Name, b.Slug), b.Slug
		checked, err := c.boards.Check(ctx, slug)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The board " + name + " could not be checked", Detail: doctor.Said(err),
				Key: "unchecked:" + slug})
			continue
		}
		if kind := doctor.Shared(filepath.Dir(checked.File)); kind != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The board " + name + " is on a " + kind + " file system",
				Detail: checked.File, Key: "shared:" + slug,
				Fix: "Keep the icebath folder on a disk of this computer: the file of a board can be damaged where locks do not hold."})
		}
		switch checked.Status {
		case "corrupt":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The file of the board " + name + " is damaged",
				Detail: strs.Clip(strings.Join(checked.Messages, "; "), 160), Key: "corrupt:" + slug,
				Fix: "Restore the board from a backup, or export what it still reads with /kanban and start it again."})
		case "mendable":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The indexes of the board " + name + " are out of step with its tasks",
				Detail: strings.Join(checked.Reindexed, ", "), Key: "indexes:" + slug,
				Fix: "Let the doctor rebuild them, or run /kanban repair on the board; a copy of the file is kept first.",
				Repair: func(ctx context.Context) (string, error) {
					repaired, err := c.boards.Repair(ctx, slug)
					if err != nil {
						return "", err
					}
					return "Rebuilt " + strs.Count(len(repaired.Reindexed), "index") + " of the board " + name + ", the file now " +
						repaired.Status, nil
				}})
		case "ok":
			whole++
		}
	}
	if whole > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The files of " + strs.Count(whole, "board") + " are whole"})
	}
	return out, nil
}
