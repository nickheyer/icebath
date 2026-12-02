package status

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/references"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	references *references.References
}

func Register(host *status.Status, rf *references.References) {
	host.Register(report{references: rf})
}

// Whether messages attach with @ and the prefixes they read; in the full report each prefix with what attaches it, the limits, what a path
// outside the folder needs, whether chat apps attach, and what came of the references since icebath started
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "References", Value: "Off, so an @ in a message attaches nothing", Mark: status.Off}
	known := r.references.Known(cfg)
	if cfg.GetBool(referencesconfig.Enabled) {
		var names []string
		for _, prefix := range known {
			names = append(names, "@"+prefix.Name)
		}
		row.Value, row.Mark = "On: "+strs.AndMore(names, 6), status.Good
		if len(known) == 0 {
			row.Value, row.Mark = "On, and no prefix is brought, so an @ attaches nothing", status.Warn
		}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
	}
	for _, prefix := range known {
		value := strs.Sentence(prefix.About)
		if prefix.From != "" {
			value = strings.TrimSuffix(value, ".") + ", from " + prefix.From
		}
		child := status.Row{Label: prefix.Written(), Value: strings.TrimSuffix(value, ".")}
		if prefix.Lacks != nil {
			if lacks := prefix.Lacks(cfg); lacks != "" {
				child.Mark, child.Notes = status.Warn, []string{"It attaches nothing now, as " + strs.Lower(strs.Sentence(lacks))}
			}
		}
		row.Rows = append(row.Rows, child)
	}
	outside := map[string]string{referencesconfig.OutsideAsk: "Asked first", referencesconfig.OutsideAllow: "Read without asking",
		referencesconfig.OutsideNever: "Never read"}
	chats := "May not attach with @"
	if cfg.GetBool(referencesconfig.Chats) {
		chats = "May attach files of the session's folder and web pages"
	}
	tally := r.references.Tally()
	row.Rows = append(row.Rows,
		status.Row{Label: "Per message", Value: "At most " + strs.Count(max(cfg.GetInt(referencesconfig.Max), 1), "reference")},
		status.Row{Label: "Share of the window", Value: fmt.Sprintf("Warned past %s, not sent past %s", percent(cfg.Get(referencesconfig.WarnShare)),
			percent(cfg.Get(referencesconfig.RefuseShare)))},
		status.Row{Label: "Files outside the folder", Value: outside[cfg.GetString(referencesconfig.Outside)]},
		status.Row{Label: "People in chat apps", Value: chats},
		status.Row{Label: "Since icebath started", Value: fmt.Sprintf("%s with references, %s attached, %s failed, %s not sent",
			strs.Count(tally.Messages, "message"), strs.Count(tally.Attached, "reference"), strs.Number(float64(tally.Failed)),
			strs.Number(float64(tally.Refused)))},
	)
	return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
}

// A share of the window as a percentage
func percent(value any) string {
	return fmt.Sprintf("%d%%", int(min(max(cast.ToFloat64(value), 0), 1)*100))
}
