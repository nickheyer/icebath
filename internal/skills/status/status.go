package status

import (
	"cmp"
	"context"

	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	skills *skills.Skills
}

func Register(host *status.Status, sk *skills.Skills) {
	host.Register(report{skills: sk})
}

// The skills of the profile: how many the agent can load in the brief report; how many are turned off and where they come from in the
// full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	scope := r.skills.Scope(ask.Config, "")
	loadable := scope.Loadable(false)
	every := scope.Loadable(true)
	row := status.Row{Label: "Skills", Value: strs.Count(len(loadable), "skill") + " the agent can load"}
	if off := len(every) - len(loadable); off > 0 {
		row.Value += ", " + strs.Number(float64(off)) + " turned off"
	}
	rows := []status.Row{row}
	if held := waiting(scope.Home()); held != nil {
		rows = append(rows, *held)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Extensions, Rows: rows}}
	}
	// Skills of each folder they were found in, in the order the folders were met
	var roots []string
	counts := map[string]int{}
	for _, entry := range loadable {
		if counts[entry.Root] == 0 {
			roots = append(roots, entry.Root)
		}
		counts[entry.Root]++
	}
	for _, root := range roots {
		rows[0].Rows = append(rows[0].Rows, status.Row{Label: cmp.Or(root, "Built in"), Value: strs.Count(counts[root], "skill")})
	}
	return []status.Section{{Name: status.Extensions, Rows: rows}}
}

// The row of the changes to skills and to the agent's notes held for approval, nil while none waits
func waiting(home string) *status.Row {
	var parts []string
	var notes []string
	for _, queue := range []struct{ subsystem, of string }{{pending.Skills, "to skills"}, {pending.Memory, "to the agent's notes"}} {
		records, unreadable, err := pending.Of(home, queue.subsystem).List()
		if err != nil {
			notes = append(notes, "The changes "+queue.of+" held for approval can't be read: "+strs.Sentence(err.Error()))
			continue
		}
		if unreadable > 0 {
			notes = append(notes, strs.Count(unreadable, "file")+" of the changes "+queue.of+" held for approval can't be read.")
		}
		if len(records) > 0 {
			parts = append(parts, strs.Count(len(records), "change")+" "+queue.of)
		}
	}
	if len(parts) == 0 && len(notes) == 0 {
		return nil
	}
	row := status.Row{Label: "Waiting for approval", Value: strs.And(parts), Mark: status.Warn, Notes: notes}
	if len(parts) == 0 {
		row.Value, row.Mark = "Can't be read", status.Bad
	}
	return &row
}
