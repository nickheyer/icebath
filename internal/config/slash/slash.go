package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configserver "github.com/lotekrelay/icebath/v2/internal/config/server"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// hitsShown caps how many search hits /settings lists before it says how many more match.
const hitsShown = 10

// Register adds /settings to registry. verbs are the search and the checks /settings shares with ConfigService.
func Register(registry *slash.Registry, verbs *configserver.Verbs) {
	command := views.Of("settings", "[@profile] [section, setting key or words to search for]", "Change how icebath and the agent work",
		func(ctx context.Context, cfg *config.Config, call *slash.Call, target string) (string, error) {
			return settings(ctx, cfg, call, target, verbs)
		})
	command.Aliases = []string{"config", "preferences"}
	command.Values = values
	registry.Register(slash.Commands{command})
}

// values offers the keys of the settings areas and of every setting a person edits, and the words for the settings files and their
// check.
func values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	var out []slash.Value
	for _, section := range ask.Config.Sections() {
		if section.Parent == "" || section.Area {
			out = append(out, slash.Value{Text: section.Key, About: section.Title})
		}
		for _, setting := range section.Settings {
			if !setting.Internal {
				out = append(out, slash.Value{Text: setting.Key, About: setting.Title})
			}
		}
	}
	return append(out, slash.Value{Text: config.FilesTarget, About: "Settings files and keys file"},
		slash.Value{Text: config.CheckTarget, About: "Find errors and missing keys"})
}

// settings answers for what the argument names and asks the client to open it: a setting, a field of a table entry or a whole entry, a
// section by key or title, the settings files, their check, or else the sections and settings that hold the argument's words. With no
// argument it lists the settings areas.
func settings(ctx context.Context, cfg *config.Config, call *slash.Call, target string, verbs *configserver.Verbs) (string, error) {
	if target == "" {
		lines := []string{"Settings of profile " + cfg.Profile() + ":"}
		for _, section := range cfg.Sections() {
			if section.Parent == "" || section.Area {
				lines = append(lines, fmt.Sprintf("- %s (%s): %s", section.Title, section.Key, strs.Filled(section.About, "settings")))
			}
		}
		return strings.Join(lines, "\n"), nil
	}
	if _, setting, ok := cfg.Setting(target); ok {
		call.Open(slash.OpenSetting(setting.Key))
		said := fmt.Sprintf("%s (%s) is %s. %s", setting.Title, setting.Key, held(cfg, setting), setting.About)
		return said + together(cfg, verbs, setting), nil
	}
	if section, ok := cfg.Section(target); ok {
		return area(cfg, call, section), nil
	}
	if table, path, ok := cfg.Under(target); ok {
		return entry(cfg, call, table, path), nil
	}
	// The words for the settings files and their check come before a section title, which may hold the same word.
	switch strings.ToLower(target) {
	case config.FilesTarget:
		return files(ctx, cfg, verbs)
	case config.CheckTarget:
		return checked(ctx, cfg, verbs)
	}
	if section, ok := found(cfg, target); ok {
		return area(cfg, call, section), nil
	}
	hits, err := verbs.Find(lang.Of(ctx), cfg, target)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("No setting or settings section is named %s or holds those words. /settings lists the sections.", strs.Typed(target))
	}
	lines := []string{"Settings that match " + strs.Typed(target) + ":"}
	for _, hit := range hits[:min(len(hits), hitsShown)] {
		lines = append(lines, hitLine(hit))
	}
	if more := len(hits) - hitsShown; more > 0 {
		verb := "match"
		if more == 1 {
			verb = "matches"
		}
		lines = append(lines, fmt.Sprintf("%s %s as well. Add words to narrow the search.", strs.Count(more, "other setting or section"), verb))
	}
	return strings.Join(lines, "\n"), nil
}

// together says which settings are set together with setting, each with its title and key: the settings a choice of setting sets
// as well, and the setting whose choices set setting. It is empty when there are none, and starts with a space otherwise.
func together(cfg *config.Config, verbs *configserver.Verbs, setting config.Setting) string {
	named := func(key string) string {
		if _, other, ok := cfg.Setting(key); ok && other.Title != "" {
			return fmt.Sprintf("%s (%s)", other.Title, other.Key)
		}
		return key
	}
	beside, coveredBy := verbs.Beside(cfg, setting)
	said := ""
	if len(beside) > 0 {
		names := make([]string, len(beside))
		for i, key := range beside {
			names[i] = named(key)
		}
		said += " Choosing it sets " + strs.And(names) + " as well."
	}
	if coveredBy != "" {
		said += " A choice of " + named(coveredBy) + " sets it as well, so the two are changed together."
	}
	return said
}

// hitLine says one search hit: its title, its key and its description.
func hitLine(hit *configv1.Hit) string {
	line := fmt.Sprintf("- %s (%s)", hit.GetTitle(), hit.GetKey())
	if about := hit.GetDescription(); about != "" {
		line += ": " + about
	}
	return line
}

// area answers with the settings of a section and asks the client to open it.
func area(cfg *config.Config, call *slash.Call, section config.Section) string {
	call.Open(slash.OpenArea(section.Key))
	lines := []string{fmt.Sprintf("%s (%s): %s.", section.Title, section.Key, strs.Filled(section.About, "settings"))}
	for _, setting := range section.Settings {
		if !setting.Internal {
			lines = append(lines, fmt.Sprintf("- %s (%s): %s", setting.Title, setting.Key, held(cfg, setting)))
		}
	}
	return strings.Join(lines, "\n")
}

// entry answers for a key inside a table setting and asks the client to open it: a declared field of an entry says what it holds, a
// group of fields says each of its fields, and an entry says each declared field.
func entry(cfg *config.Config, call *slash.Call, table config.Setting, path string) string {
	name, rest, _ := config.Cut(path)
	noun := strs.Filled(entryNoun(table), "entry")
	if field, ok := table.EntryField(path); ok {
		field.Secret = field.Secret || table.Secret
		call.Open(slash.OpenSetting(field.Key))
		return fmt.Sprintf("%s of %s %s (%s) is %s. %s", field.Title, noun, name, field.Key, held(cfg, field), field.About)
	}
	key := table.Key + "." + config.Escape(name)
	call.Open(slash.OpenSetting(key))
	// A table whose entries are single values says the value of the entry as its one field says it.
	if part, ok := table.Part(config.Escape(name)); ok && rest == "" {
		part.Secret = part.Secret || table.Secret
		return fmt.Sprintf("%s %s of %s (%s) is %s.", strs.Capital(noun), name, table.Title, key, held(cfg, part))
	}
	lines := []string{fmt.Sprintf("%s %s of %s (%s):", strs.Capital(noun), name, table.Title, key)}
	if table.Entry != nil {
		group := strings.ToLower(strings.ReplaceAll(rest, `\.`, ".")) + "."
		for _, declared := range table.Entry.Fields {
			if declared.Key == "" || declared.Internal || rest != "" && !strings.HasPrefix(strings.ToLower(declared.Key), group) {
				continue
			}
			if field, ok := table.EntryField(config.Escape(name) + "." + declared.Key); ok {
				field.Secret = field.Secret || table.Secret
				lines = append(lines, fmt.Sprintf("- %s (%s): %s", field.Title, field.Key, held(cfg, field)))
			}
		}
	}
	switch {
	case len(lines) > 1:
		return strings.Join(lines, "\n")
	case rest != "":
		return fmt.Sprintf("%s %s of %s (%s) declares no field %s.", strs.Capital(noun), name, table.Title, key, rest)
	}
	// An entry of a table that declares no fields is said only to be there, so nothing it holds is printed.
	state := "not set"
	if config.Dig(cfg.Written(table.Key), config.Escape(name)) != nil {
		state = "set"
	}
	return fmt.Sprintf("%s %s of %s (%s) is %s.", strs.Capital(noun), name, table.Title, key, state)
}

// entryNoun returns the noun one entry of table is, or empty when the table names none.
func entryNoun(table config.Setting) string {
	if table.Entry == nil {
		return ""
	}
	return table.Entry.Noun
}

// files answers with where the profile's settings files and keys file are, whether each exists, and who manages them.
func files(ctx context.Context, cfg *config.Config, verbs *configserver.Verbs) (string, error) {
	told, err := verbs.Files(ctx, cfg)
	if err != nil {
		return "", err
	}
	where := func(path string, exists bool) string {
		if exists || path == "" {
			return path
		}
		return path + " (not created yet)"
	}
	lines := []string{"Settings files of profile " + told.GetProfile() + " on " + strs.Filled(told.GetHost(), "this computer") + ":"}
	if own := told.GetOwn(); own != "" {
		lines = append(lines, "- Settings file: "+where(own, told.GetOwnExists()))
		if told.GetOwnExists() && told.GetBackups() != "" {
			lines = append(lines, "- Backups: "+told.GetBackups())
		}
	} else {
		lines = append(lines, "- Settings: "+strs.Filled(told.GetRemote(), "Remote settings"))
	}
	lines = append(lines, "- Keys file: "+where(told.GetEnv(), told.GetEnvExists()),
		"- Shared settings: "+where(told.GetShared(), told.GetSharedExists()))
	if dir := told.GetManagedDir(); dir != "" {
		lines = append(lines, fmt.Sprintf("- Administrator settings: %s (%s and %s)", dir, strs.Count(len(told.GetManagedKeys()), "setting"),
			strs.Count(len(told.GetManagedEnv()), "variable")))
	}
	switch {
	case told.GetManagedSystem() != "":
		lines = append(lines, told.GetManagedSystem()+" manages this install, so its settings files cannot be changed.")
	case told.GetOwn() == "":
		lines = append(lines, "This profile keeps its settings remotely without a file. Change them with /settings.")
	default:
		lines = append(lines, "Your icebath client opens these files for editing. Changes apply the next time icebath reads the setting. "+
			"/settings check finds errors and missing keys.")
	}
	return strings.Join(lines, "\n"), nil
}

// checked answers with what the check of the profile's settings finds: the problems in its settings files, the keys missing, the keys
// set, and the keys nothing sets.
func checked(ctx context.Context, cfg *config.Config, verbs *configserver.Verbs) (string, error) {
	report, err := verbs.Check(ctx, cfg)
	if err != nil {
		return "", err
	}
	lines := []string{"No problems found in the settings files."}
	if found := report.GetDiagnostics(); len(found) > 0 {
		lines = []string{"Problems:"}
		for _, problem := range found {
			lines = append(lines, "- "+problem)
		}
	}
	named := func(variable *configv1.Variable) string {
		if about := variable.GetAbout(); about != "" {
			return "- " + variable.GetName() + ": " + about
		}
		return "- " + variable.GetName()
	}
	var missing, set, unset []string
	for _, variable := range report.GetRequired() {
		if variable.GetSet() {
			set = append(set, named(variable))
		} else {
			missing = append(missing, named(variable))
		}
	}
	for _, variable := range report.GetOptional() {
		if variable.GetSet() {
			set = append(set, named(variable))
		} else {
			unset = append(unset, variable.GetName())
		}
	}
	if len(missing) > 0 {
		lines = append(append(lines, "Missing keys:"), missing...)
	}
	if len(set) > 0 {
		lines = append(append(lines, "Keys set:"), set...)
	}
	if len(unset) > 0 {
		verb := " are not set: "
		if len(unset) == 1 {
			verb = " is not set: "
		}
		lines = append(lines, strs.Count(len(unset), "other key")+verb+strings.Join(unset, ", ")+".")
	}
	if strays := report.GetStrays(); len(strays) > 0 {
		lines = append(lines, "Remote settings that nothing reads: "+strings.Join(strays, ", ")+". /doctor removes them.")
	}
	return strings.Join(lines, "\n"), nil
}

// found returns the section target names by key or by title.
func found(cfg *config.Config, target string) (config.Section, bool) {
	if section, ok := cfg.Section(target); ok {
		return section, true
	}
	for _, section := range cfg.Sections() {
		if strings.EqualFold(section.Key, target) || strings.EqualFold(section.Title, target) {
			return section, true
		}
	}
	return config.Section{}, false
}

// held says what a setting holds the way a settings view shows it (security.Said), and for a secret only whether it is set. The
// value is read as written, so a variable reference is said as typed and never as what it expands to. A table or a list of records is
// said as a count, so no field of an entry is printed, secret or not. An address, a value or an item of a list, is said without
// its credentials or fragment and with its query but for the value of a parameter that names a credential, and any other text
// without the keys and passwords redact recognizes in it.
func held(cfg *config.Config, setting config.Setting) string {
	if setting.Secret {
		if filled(cfg.Get(setting.Key)) {
			return "set"
		}
		return "not set"
	}
	shown, _ := cfg.Showing(setting, cfg.Written(setting.Key))
	text := security.Said(setting, shown)
	if text == "" {
		return "blank"
	}
	return strs.Line(text)
}

// filled reports whether value holds anything: a non-blank text, a non-empty list or table, or any other value.
func filled(value any) bool {
	switch held := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(held) != ""
	case []string:
		return len(held) > 0
	case []any:
		return len(held) > 0
	case map[string]any:
		return len(held) > 0
	}
	return true
}
