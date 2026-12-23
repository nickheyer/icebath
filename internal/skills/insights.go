package skills

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
)

// Insights returns skill usage and edit counts for the configured profile, returning any usage read error alongside known skills.
func (s *Skills) Insights(cfg *config.Config) (insights.Skills, error) {
	scope := s.Scope(cfg, "")
	out := insights.Skills{Loads: []string{ViewTool}, Edits: []string{ManageTool}}
	usage, err := scope.Usage()
	add := func(name, category string) {
		skill := insights.Skill{Name: name, Category: category}
		if record := usage[name]; record != nil {
			skill.Uses = record.UseCount + record.PatchCount
			if at, err := time.Parse(time.RFC3339Nano, record.Activity()); err == nil {
				skill.Last = at
			}
		}
		out.Known = append(out.Known, skill)
	}
	for _, entry := range scope.Loadable(true) {
		add(entry.Name, entry.Category)
	}
	for _, plugin := range scope.Plugins() {
		add(plugin.Qualified(), plugin.Namespace)
	}
	return out, err
}
