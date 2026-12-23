package status

import (
	"context"
	"fmt"
	"strings"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	memory *memory.Memory
}

// search builds the status row describing memory query rewriting.
func search(ask status.Ask) status.Row {
	key := auxiliaryconfig.Key + "." + memoryconfig.RewriteTask + "."
	row := status.Row{Label: "Memory search", Value: "Uses the original message", Mark: status.Off}
	if ask.Config.GetBool(key + memoryconfig.RewriteEnabled) {
		row.Value, row.Mark = "Uses a query rewritten by a helper model", status.Good
		if model := ask.Config.GetString(key + auxiliaryconfig.Model); model != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Model", Value: model})
		}
	}
	return row
}

func Register(host *status.Status, mh *memory.Memory) {
	host.Register(report{memory: mh})
}

// Sections returns the memory status rows for brief and full status reports.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	own := r.memory.Own(ask.Config)
	service := status.Row{Label: "Memory service", Value: "Notes only", Mark: status.Off}
	if name := own.GetString(memoryconfig.Service); name != "" {
		kind, known := r.memory.KindOf(own, name)
		switch {
		case !known:
			service.Value, service.Mark = name+" (unavailable)", status.Bad
		case kind.Lacks != nil && kind.Lacks(own) != "":
			service.Value, service.Mark = kind.Title+" ("+strings.TrimSuffix(kind.Lacks(own), ".")+")", status.Bad
		default:
			service.Value, service.Mark = kind.Title, status.Good
			for _, key := range kind.Settings {
				if _, setting, ok := own.Setting(key); ok && setting.Secret && own.GetString(key) != "" {
					service.Rows = append(service.Rows, status.Row{Label: setting.Title, Secret: own.GetString(key)})
				}
			}
			// Report overdue or skipped calls when the circuit breaker is active.
			if stuck, skipped := r.memory.Stuck(ask.Config); stuck > 0 || skipped > 0 {
				service.Mark = status.Warn
				service.Notes = append(service.Notes, fmt.Sprintf("%s overdue, %s skipped; requests will resume once the service responds.",
					strs.Count(stuck, "call"), strs.Count(skipped, "call")))
			}
			service.Rows = append(service.Rows, search(ask))
		}
	}
	if ask.Depth == status.Brief {
		if service.Mark == status.Off {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{service}}}
	}
	store := r.memory.StoreOf(own)
	notes := status.Row{Label: "Notes", Value: "Off", Mark: status.Off}
	if on := store.On(); len(on) > 0 {
		notes = status.Row{Label: "Notes", Value: "On"}
		for _, target := range []struct{ name, label string }{{memory.Notes, "MEMORY.md"}, {memory.User, "USER.md"}} {
			if !store.Enabled(target.name) {
				continue
			}
			entries, used := store.Held(target.name)
			limit := store.Limit(target.name)
			row := status.Row{Label: target.label, Value: fmt.Sprintf("%s, %s of %s characters", strs.Count(len(entries), "entry"),
				strs.Number(float64(used)), strs.Number(float64(limit)))}
			if limit > 0 && used*10 >= limit*9 {
				row.Mark = status.Warn
				row.Notes = []string{"Nearly full: the agent consolidates old entries to free space."}
			}
			notes.Rows = append(notes.Rows, row)
		}
	}
	// Show pending approvals whenever writes are queued or write_approval is enabled.
	pending := status.Row{Label: "Pending approvals", Value: "No pending changes"}
	staged, err := store.Pending().List()
	switch {
	case err != nil:
		pending.Value, pending.Mark, pending.Notes = "Unreadable", status.Bad, []string{strs.Full(err.Error())}
	case len(staged) > 0:
		pending.Value, pending.Mark = strs.Count(len(staged), "write"), status.Warn
		pending.Notes = []string{"Review them in /memory."}
	}
	if pending.Mark != status.Plain || memoryconfig.Approval(own) {
		notes.Rows = append(notes.Rows, pending)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{notes, service}}}
}
