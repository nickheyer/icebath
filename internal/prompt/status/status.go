package status

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kinds maps prompt threat sources to singular display nouns in report order.
var kinds = []struct{ source, noun string }{{prompt.SourceTool, "tool result"}, {prompt.SourceContext, "instruction file"},
	{prompt.SourceProject, "project label"}, {prompt.SourceMemory, "memory note"}, {prompt.SourceSchedule, "job prompt"}}

// dids maps threat mitigation actions to display phrases.
var dids = sync.OnceValue(func() map[string]string {
	return map[string]string{prompt.DidFence: "fenced as data", prompt.DidRemove: "omitted", prompt.DidRefuse: "rejected",
		prompt.DidKeep: "loaded anyway, owned by you"}
})

// named caps the number of recent findings shown in detailed status output.
const named = 5

// tally tracks prompt-injection findings per profile since startup.
type tally struct {
	mu       sync.Mutex
	profiles map[string]*heard
}

// heard stores per-source counts and recent findings for one profile.
type heard struct {
	counts map[string]int
	newest []heardAt
}

// heardAt pairs a threat finding with its timestamp.
type heardAt struct {
	found prompt.Found
	at    time.Time
}

// hearing records prompt findings into tally.
type hearing struct{ tally *tally }

// report renders prompt threat counts and recent findings in the Safety section.
type report struct{ tally *tally }

func Register(host *status.Status, pm *prompt.Prompt) {
	t := &tally{profiles: map[string]*heard{}}
	pm.Register(hearing{tally: t})
	host.Register(report{tally: t})
}

func (hearing) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }

func (h hearing) Heard(_ context.Context, found prompt.Found) {
	t := h.tally
	t.mu.Lock()
	defer t.mu.Unlock()
	of := t.profiles[found.Profile]
	if of == nil {
		of = &heard{counts: map[string]int{}}
		t.profiles[found.Profile] = of
	}
	of.counts[found.Source]++
	of.newest = append(of.newest, heardAt{found: found, at: time.Now()})
	if len(of.newest) > named {
		of.newest = slices.Delete(of.newest, 0, len(of.newest)-named)
	}
}

// Sections returns Safety status rows summarizing prompt threat findings for the active profile.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	t := r.tally
	t.mu.Lock()
	defer t.mu.Unlock()
	row := status.Row{Label: "Injected instructions found", Value: "None since icebath started"}
	of := t.profiles[ask.Config.Profile()]
	if of == nil {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
	}
	total, parts := 0, []string{}
	for _, kind := range kinds {
		if n := of.counts[kind.source]; n > 0 {
			total += n
			parts = append(parts, strs.Count(n, kind.noun))
		}
	}
	row.Value, row.Mark = strs.Count(total, "finding")+" since icebath started: "+strings.Join(parts, ", "), status.Warn
	if ask.Depth != status.Brief {
		named := dids()
		for _, seen := range slices.Backward(of.newest) {
			row.Rows = append(row.Rows, status.Row{Label: seen.at.Format(time.DateTime), Value: strs.Capital(seen.found.From) + ", " +
				named[seen.found.Did] + ": " + strings.Join(seen.found.Threats, ", ")})
		}
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
