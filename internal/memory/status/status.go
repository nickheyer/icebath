package status

import (
	"context"
	"fmt"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	memory *memory.Memory
}

// How memory is searched for each message: with a question the helper model makes of it, or with the message itself
func search(ask status.Ask) status.Row {
	key := auxiliaryconfig.Key + "." + memoryconfig.RewriteTask + "."
	row := status.Row{Label: "Memory search", Value: "With the message itself", Mark: status.Off}
	if ask.Config.GetBool(key + memoryconfig.RewriteEnabled) {
		row.Value, row.Mark = "With a question a helper model makes of the message", status.Good
		if model := ask.Config.GetString(key + auxiliaryconfig.Model); model != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Model", Value: model})
		}
	}
	return row
}

func Register(host *status.Status, mh *memory.Memory) {
	host.Register(report{memory: mh})
}

// What the agent remembers: the outside service in the brief report; the notes and what they hold of their limits, the writes waiting for
// the person, and the service with what it lacks in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	own := r.memory.Own(ask.Config)
	service := status.Row{Label: "Memory service", Value: "None, the notes alone", Mark: status.Off}
	if name := own.GetString(memoryconfig.Service); name != "" {
		kind, known := r.memory.KindOf(own, name)
		switch {
		case !known:
			service.Value, service.Mark = name+", which this icebath does not have", status.Bad
		case kind.Lacks != nil && kind.Lacks(own) != "":
			service.Value, service.Mark = kind.Title+", which lacks "+kind.Lacks(own), status.Bad
		default:
			service.Value, service.Mark = kind.Title, status.Good
			for _, key := range kind.Settings {
				if _, setting, ok := own.Setting(key); ok && setting.Secret && own.GetString(key) != "" {
					service.Rows = append(service.Rows, status.Row{Label: setting.Title, Secret: own.GetString(key)})
				}
			}
			// Calls running past their bound now, and those not asked while it keeps being late
			if stuck, skipped := r.memory.Stuck(ask.Config); stuck > 0 || skipped > 0 {
				service.Mark = status.Warn
				service.Notes = append(service.Notes, fmt.Sprintf("%s running late, %s skipped: the service is asked again once it answers.",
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
	store := memory.StoreOf(own)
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
				row.Notes = []string{"Nearly full: the agent folds old entries together to make room."}
			}
			notes.Rows = append(notes.Rows, row)
		}
	}
	// Writes wait while Approval is on, and with it off those of a review nobody asked for that change or remove an entry, so the row is
	// there whenever one waits
	pending := status.Row{Label: "Waiting for you", Value: "No writes"}
	staged, err := store.Pending().List()
	switch {
	case err != nil:
		pending.Value, pending.Mark, pending.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
	case len(staged) > 0:
		pending.Value, pending.Mark = strs.Count(len(staged), "write"), status.Warn
		pending.Notes = []string{"Review them in /memory."}
	}
	if pending.Mark != status.Plain || own.GetBool(memoryconfig.WriteApproval) {
		notes.Rows = append(notes.Rows, pending)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{notes, service}}}
}
