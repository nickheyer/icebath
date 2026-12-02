package skills

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
)

// What insights count of the skills of the profile of the settings: the tools that load a skill and change one, and every skill the profile
// has with the last time anything loaded, viewed or changed it and the loads and changes its record counts. Records that can't be read are
// the error, the skills and the tools given all the same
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
