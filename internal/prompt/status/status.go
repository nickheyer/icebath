package status

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of each kind of text the scanner reads, as the report counts its findings, in the order it lists them
var kinds = []struct{ source, noun string }{{prompt.SourceTool, "tool result"}, {prompt.SourceContext, "instruction file"},
	{prompt.SourceProject, "project label"}, {prompt.SourceMemory, "memory note"}, {prompt.SourceSchedule, "job prompt"}}

// What was done with the text of a finding, in words
var dids = map[string]string{prompt.DidFence: "fenced off as data", prompt.DidRemove: "left out", prompt.DidRefuse: "not kept",
	prompt.DidKeep: "loaded, being your own"}

// Most findings the report names one by one, the newest
const named = 5

// The findings of the scanner of injected instructions heard since this process started, by profile
type tally struct {
	mu       sync.Mutex
	profiles map[string]*heard
}

// Findings of one profile: how many of each kind, and the newest with when they were heard
type heard struct {
	counts map[string]int
	newest []heardAt
}

// A finding as the report names it, and when it was heard
type heardAt struct {
	found prompt.Found
	at    time.Time
}

// The prompt host's hearer that counts each finding
type hearing struct{ tally *tally }

// The findings in the Safety section of the report of the install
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

// How many findings of injected instructions this process heard of the profile asked about, by kind; in the full report the newest one by
// one, what each came from, what was found and what was done, never the text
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
		for _, seen := range slices.Backward(of.newest) {
			row.Rows = append(row.Rows, status.Row{Label: seen.at.Format(time.DateTime), Value: strs.Capital(seen.found.From) + ", " +
				dids[seen.found.Did] + ": " + strings.Join(seen.found.Threats, ", ")})
		}
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
