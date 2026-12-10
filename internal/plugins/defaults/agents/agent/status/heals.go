package status

import (
	"cmp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Row of the profile's sessions whose requests had empty messages filled in before they were sent, a provider refusing an empty message
// that is not the last. Each session is a row under it, the sessions warned that their history keeps needing it first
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
		row.Notes = []string{"Repair alarm is 0, so no session is warned when its history keeps needing repair. Set it in /settings agent."}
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
			sub.Notes = []string{"A broken message stays in its history. Start a new session with /new to leave it behind."}
		}
		row.Rows = append(row.Rows, sub)
	}
	return row
}
