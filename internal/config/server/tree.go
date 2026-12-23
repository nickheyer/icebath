package server

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// tree fills in what response, a whole List answer for cfg's profile, says about the section tree. Each setting gets the section it is
// listed with, whether it is changed and the setting whose picker sets it, and each section the area it belongs to, how many settings
// a person edits in it and below it, how many of those are changed, and the titles of the sections above it. It reads the titles as
// response holds them, so it runs once they are said in the language of the request.
func (s *service) tree(cfg *config.Config, response *configv1.ListResponse) {
	sections := make(map[string]*configv1.Section, len(response.GetSections()))
	for _, section := range response.GetSections() {
		sections[section.GetKey()] = section
	}
	settings := make(map[string]*configv1.Setting, len(response.GetSettings()))
	for _, setting := range response.GetSettings() {
		if _, listed := settings[strings.ToLower(setting.GetKey())]; !listed {
			settings[strings.ToLower(setting.GetKey())] = setting
		}
	}
	// A setting a picker sets beside its own value is covered by the first setting, in List order, whose picker sets it.
	for _, setting := range response.GetSettings() {
		for _, key := range setting.GetPicker().GetBeside() {
			if other := settings[strings.ToLower(key)]; other != nil && other != setting && other.GetCoveredBy() == "" {
				other.CoveredBy = setting.GetKey()
			}
		}
	}
	for _, setting := range response.GetSettings() {
		setting.Changed = moved(setting.GetSource()) || slices.ContainsFunc(setting.GetPicker().GetBeside(), func(key string) bool {
			if other := settings[strings.ToLower(key)]; other != nil {
				return moved(other.GetSource())
			}
			return moved(sourceAt(cfg, key))
		})
		if setting.GetEntryOf() == "" {
			setting.Place = listedAt(sections[setting.GetSection()], setting.GetSection())
		}
	}
	listedWith := map[string][]*configv1.Setting{}
	for _, setting := range response.GetSettings() {
		if edited(setting) {
			listedWith[setting.GetPlace()] = append(listedWith[setting.GetPlace()], setting)
		}
	}
	// The settings of a section that is neither an area nor joined to another section count toward its parent.
	counted := map[string][]*configv1.Section{}
	for _, section := range response.GetSections() {
		if section.GetInto() == "" && !section.GetArea() {
			counted[section.GetParent()] = append(counted[section.GetParent()], section)
		}
	}
	totals, changes, seen := map[string]int32{}, map[string]int32{}, map[string]bool{}
	var count func(key string) (int32, int32)
	count = func(key string) (int32, int32) {
		if seen[key] {
			return totals[key], changes[key]
		}
		seen[key] = true
		var total, changed int32
		for _, setting := range listedWith[key] {
			total++
			if setting.GetChanged() {
				changed++
			}
		}
		for _, inner := range counted[key] {
			inside, differing := count(inner.GetKey())
			total, changed = total+inside, changed+differing
		}
		totals[key], changes[key] = total, changed
		return total, changed
	}
	// A walk up the tree stops after as many steps as there are sections, so a cycle of parents ends.
	steps := len(sections) + 1
	for _, section := range response.GetSections() {
		section.Total, section.Changed = count(section.GetKey())
		for at, left := section, steps; at != nil && left > 0; at, left = sections[up(at)], left-1 {
			if at.GetArea() {
				section.AreaOf = at.GetKey()
				break
			}
		}
		var trail []string
		for at, left := sections[up(section)], steps; at != nil && left > 0; at, left = sections[up(at)], left-1 {
			if at.GetInto() == "" {
				trail = append(trail, at.GetTitle())
			}
		}
		slices.Reverse(trail)
		section.Trail = trail
	}
}

// up returns the key of the section a section sits in on the way to its area: the section into names when it joins another, nothing
// for an area, and else its parent.
func up(section *configv1.Section) string {
	switch {
	case section.GetInto() != "":
		return section.GetInto()
	case section.GetArea():
		return ""
	}
	return section.GetParent()
}

// listedAt returns the key of the section the settings of the section at key are listed with: the section into names when section, the
// section at key, joins another, and key itself otherwise.
func listedAt(section *configv1.Section, key string) string {
	if section != nil && section.GetInto() != "" {
		return section.GetInto()
	}
	return key
}

// edited reports whether setting is one a person edits where it is listed, so the counts of its section count it: it is not internal,
// not custom, not set beside another setting's value and not a field of a table entry.
func edited(setting *configv1.Setting) bool {
	return !setting.GetInternal() && !setting.GetCustom() && setting.GetCoveredBy() == "" && setting.GetEntryOf() == ""
}

// moved reports whether source says a value other than the default is in force.
func moved(source configv1.Source) bool {
	return source != configv1.Source_SOURCE_DEFAULT && source != configv1.Source_SOURCE_UNSPECIFIED
}

// sourceAt returns where the value in force of the setting or the declared field of a table entry at key comes from: the default for a
// field the settings file holds at its default, as List says it, and the unspecified source for a key that names neither.
func sourceAt(cfg *config.Config, key string) configv1.Source {
	if _, setting, ok := cfg.Setting(key); ok {
		source, _ := cfg.Source(setting)
		return sourceOf(source)
	}
	table, path, ok := cfg.Under(key)
	if !ok {
		return configv1.Source_SOURCE_UNSPECIFIED
	}
	field, ok := table.EntryField(path)
	if !ok {
		return configv1.Source_SOURCE_UNSPECIFIED
	}
	source, _ := cfg.Source(field)
	if source == config.FromFile && config.Equal(cfg.Written(field.Key), field.DefaultValue()) {
		return configv1.Source_SOURCE_DEFAULT
	}
	return sourceOf(source)
}

// sets reports whether the picker of setting sets the setting at key beside its own value.
func (s *service) sets(setting config.Setting, key string) bool {
	return slices.ContainsFunc(s.beside(setting), func(beside string) bool { return strings.EqualFold(beside, key) })
}

// coverer returns the key of the setting whose picker sets the setting at key beside its own value, or empty, as List finds it: for a
// setting the first listed setting in List order, and for a field of an entry of table, path being the field's path inside the table,
// the first field the entry declares.
func (s *service) coverer(cfg *config.Config, key string, table config.Setting, path string) string {
	if table.Key == "" {
		for _, section := range config.Listed(cfg.Sections()) {
			for _, setting := range section.Settings {
				if !strings.EqualFold(setting.Key, key) && cfg.Shown(setting) && s.sets(setting, key) {
					return setting.Key
				}
			}
		}
		return ""
	}
	if table.Entry == nil {
		return ""
	}
	name, _, _ := config.Cut(path)
	for _, declared := range table.Entry.Fields {
		if declared.Key == "" || declared.Picks == "" {
			continue
		}
		field, ok := table.EntryField(config.Escape(name) + "." + declared.Key)
		if ok && !strings.EqualFold(field.Key, key) && s.sets(field, key) {
			return field.Key
		}
	}
	return ""
}

// changedWith reports whether message, a setting as Get reads it, is changed: the value in force is not the default, or the value of a
// setting its picker sets beside it is not.
func changedWith(cfg *config.Config, message *configv1.Setting) bool {
	return moved(message.GetSource()) || slices.ContainsFunc(message.GetPicker().GetBeside(), func(key string) bool {
		return moved(sourceAt(cfg, key))
	})
}

// fieldGroups returns the groups of fields entry declares, as Entry.groups lists them: each dotted part a field key starts with, in the
// order its first field is declared and a group inside another after it, titled from its last part.
func fieldGroups(entry *config.Entry) []*configv1.Option {
	var out []*configv1.Option
	seen := map[string]bool{}
	for _, field := range entry.Fields {
		parts := strings.Split(field.Key, ".")
		for i := 1; i < len(parts); i++ {
			key := strings.Join(parts[:i], ".")
			if seen[strings.ToLower(key)] {
				continue
			}
			seen[strings.ToLower(key)] = true
			out = append(out, &configv1.Option{Value: key, Title: groupTitle(parts[i-1])})
		}
	}
	return out
}

// groupTitle returns the title of the group of entry fields named group: its words, the first one capitalized.
func groupTitle(group string) string {
	return strs.Capital(strings.ReplaceAll(strings.ReplaceAll(group, "_", " "), "-", " "))
}

// scopes returns the title and the description of each scope a setting or a section takes, in language l.
func scopes(l *lang.Language) []*configv1.ScopeTitle {
	out := []*configv1.ScopeTitle{
		{Scope: configv1.Scope_SCOPE_PROFILE, Title: "This profile",
			Description: "Kept with the settings of this profile, so a change reaches this profile alone."},
		{Scope: configv1.Scope_SCOPE_GLOBAL, Title: "Every profile",
			Description: "Kept in the shared settings file, so a change reaches every profile of the settings folder."},
	}
	for _, scope := range out {
		id := "scope:" + strings.ToLower(strings.TrimPrefix(scope.GetScope().String(), "SCOPE_"))
		scope.Title, scope.Description = l.Copy(id+":title", scope.GetTitle()), l.Copy(id+":about", scope.GetDescription())
	}
	return out
}
