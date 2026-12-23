package doctor

import (
	"cmp"
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// files checks the integrity and filesystem safety of every kanban board database without modifying it.
func (c checks) files(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	boards, err := c.boards.List(false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Failed to read board list", Detail: doctor.Said(err), Key: "unread",
			Fix: "Fix or move aside the board index in icebath's kanban directory."}}, nil
	}
	var out []doctor.Finding
	intact := 0
	for _, b := range boards {
		name, slug := cmp.Or(b.Name, b.Slug), b.Slug
		checked, err := c.boards.Check(ctx, slug)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Could not check board " + name, Detail: doctor.Said(err),
				Key: "unchecked:" + slug})
			continue
		}
		if kind := doctor.Shared(filepath.Dir(checked.File)); kind != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Board " + name + " is on a " + kind + " file system",
				Detail: checked.File, Key: "shared:" + slug,
				Fix: "Keep the icebath directory on a local disk. Board databases can corrupt on file systems with unreliable locks."})
		}
		switch checked.Status {
		case "corrupt":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Board " + name + " database is corrupt",
				Detail: strings.Join(checked.Messages, "; "), Key: "corrupt:" + slug,
				Fix: "Restore the board from a backup, or export readable data with /kanban and recreate it."})
		case "mendable":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Indexes for board " + name + " do not match its tasks",
				Detail: strings.Join(checked.Reindexed, ", "), Key: "indexes:" + slug,
				Fix: "Run doctor repair or /kanban repair on the board. The file is backed up first.",
				Repair: func(ctx context.Context) (string, error) {
					repaired, err := c.boards.Repair(ctx, slug)
					if err != nil {
						return "", err
					}
					return "Rebuilt " + strs.Count(len(repaired.Reindexed), "index") + " for board " + name + " (status: " +
						repaired.Status + ")", nil
				}})
		case "ok":
			intact++
		}
	}
	if intact > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(intact, "board") + " database files intact"})
	}
	return out, nil
}
