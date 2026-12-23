package status

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// healRow reports profile sessions with empty non-final messages that were filled in before sending, listing escalated sessions first.
func healRow(cfg *config.Config, stats map[string]server.HealStats) status.Row {
	type session struct {
		id string
		server.HealStats
	}
	var sessions []session
	warned := 0
	for id, s := range stats {
		if s.Profile != cfg.Profile() {
			continue
		}
		sessions = append(sessions, session{id: id, HealStats: s})
		if s.Escalated {
			warned++
		}
	}
	row := status.Row{Label: "Transcript repair", Value: "None needed", Mark: status.Good}
	if threshold := cfg.GetInt(agentconfig.HealEscalation); threshold <= 0 {
		row.Notes = []string{"Repair escalation is 0, so repeated transcript repairs do not trigger warnings. Configure it in /settings agent."}
	}
	if len(sessions) == 0 {
		return row
	}
	row.Value, row.Mark = strs.Count(len(sessions), "session")+" repaired", status.Plain
	if warned > 0 {
		row.Value, row.Mark = row.Value+", "+strs.Count(warned, "session")+" warned", status.Warn
	}
	slices.SortFunc(sessions, func(x, y session) int {
		if x.Escalated != y.Escalated {
			if x.Escalated {
				return -1
			}
			return 1
		}
		return cmp.Or(y.Events-x.Events, strings.Compare(x.id, y.id))
	})
	for _, s := range sessions {
		sub := status.Row{Label: s.id, Value: "Repaired before " + strs.Count(s.Events, "request") + ", " + strs.Count(s.Healed, "message") +
			" filled in"}
		if s.Escalated {
			sub.Mark = status.Warn
			sub.Notes = []string{"An empty message remains in the session history. Start a new session with /new to clear it."}
		}
		row.Rows = append(row.Rows, sub)
	}
	return row
}
