package cli

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// statusTag returns the primary status or provenance label for setting.
func statusTag(setting *configv1.Setting) string {
	switch {
	case setting.GetInvalid():
		return "invalid"
	case setting.GetLocked() != "" || setting.GetSource() == configv1.Source_SOURCE_MANAGED:
		return "locked"
	case setting.GetVariable() != "":
		return "env " + setting.GetVariable()
	case setting.GetApply() == configv1.Apply_APPLY_RESTART:
		return "restart"
	case setting.GetApply() == configv1.Apply_APPLY_NEW_SESSIONS:
		return "new sessions"
	case setting.GetSource() == configv1.Source_SOURCE_FILE:
		return "changed"
	}
	return setting.GetFrom()
}

// scopeTag returns the short label for a setting scope.
func scopeTag(scope configv1.Scope) string {
	switch scope {
	case configv1.Scope_SCOPE_PROFILE:
		return "profile"
	case configv1.Scope_SCOPE_GLOBAL:
		return "global"
	case configv1.Scope_SCOPE_CLIENT:
		return "client"
	}
	return ""
}

// tag formats status, scope, and client applicability tags for setting.
func tag(setting *configv1.Setting) string {
	var parts []string
	if status := statusTag(setting); status != "" {
		parts = append(parts, status)
	}
	clients := setting.GetClients()
	scope := setting.GetScope()
	if scope == configv1.Scope_SCOPE_CLIENT && len(clients) > 0 {
		parts = append(parts, "client: "+strings.Join(clients, ", "))
	} else {
		if label := scopeTag(scope); label != "" {
			parts = append(parts, label)
		}
		if len(clients) > 0 {
			parts = append(parts, "clients: "+strings.Join(clients, ", "))
		}
	}
	return strings.Join(parts, " · ")
}

// table formats two-column name/value rows with an optional dimmed third note column.
type table struct {
	c    *cli.Console
	rows [][3]string
}

func (t *table) add(name, value, note string) { t.rows = append(t.rows, [3]string{name, value, note}) }

func (t *table) print() {
	names := 0
	for _, row := range t.rows {
		names = max(names, ansi.StringWidth(row[0]))
	}
	for _, row := range t.rows {
		line := "  " + row[0] + strings.Repeat(" ", names-ansi.StringWidth(row[0])) + "   " + row[1]
		if row[2] != "" {
			line += "   " + t.c.Paint(row[2], cli.Dim)
		}
		fmt.Fprintln(t.c.Out(), line)
	}
	t.rows = t.rows[:0]
}

// showConfig prints the active profile's managed overrides, config files, API keys, settings sections, chat apps, skill variables, and edit hints.
func showConfig(cmd *cobra.Command, service configv1connect.ConfigServiceClient, profile string) error {
	ctx := cmd.Context()
	files, err := service.Files(ctx, &configv1.FilesRequest{Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	listed, err := service.List(ctx, &configv1.ListRequest{Profile: profile, Bare: true})
	if err != nil {
		return refused(cmd, err)
	}
	extra, err := service.Show(ctx, &configv1.ShowRequest{Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	c := cli.NewConsole(cmd)
	rows := &table{c: c}
	heading := func(title string) {
		c.Blank()
		c.Say(title, cli.Cyan, cli.Bold)
	}
	c.Blank()
	c.Say("Settings for profile "+listed.GetProfile(), cli.Bold)
	if keys, env := files.GetManagedKeys(), files.GetManagedEnv(); len(keys) > 0 || len(env) > 0 {
		c.Blank()
		c.Say("⚠ Your administrator sets some of these in "+files.GetManagedDir()+". They can't be changed here.", cli.Yellow)
		if len(keys) > 0 {
			c.Say("  Settings: "+strings.Join(keys, ", "), cli.Yellow)
		}
		if len(env) > 0 {
			c.Say("  Variables: "+strings.Join(env, ", "), cli.Yellow)
		}
	}
	if system := files.GetManagedSystem(); system != "" {
		c.Blank()
		c.Say("⚠ This copy of icebath is managed by "+system+". Update settings through "+system+".", cli.Yellow)
	}
	heading("Files")
	rows.add("Settings file", cmp.Or(files.GetOwn(), files.GetRemote()), "")
	// Timestamped config backups kept for restoring broken files.
	if copies := files.GetBackups(); copies != "" {
		rows.add("Backups", copies, "")
	}
	rows.add("Shared settings file", files.GetShared(), "")
	rows.add("Keys file", files.GetEnv(), "")
	rows.add("Program folder", extra.GetInstall(), "")
	rows.print()
	heading("API keys")
	for _, key := range extra.GetKeys() {
		rows.add(key.GetLabel(), key.GetValue(), "")
	}
	rows.print()
	showSections(c, listed)
	heading("Chat apps")
	for _, app := range extra.GetPlatforms() {
		state := "Off"
		if app.GetSet() {
			state = "On"
		}
		rows.add(app.GetLabel(), state, "")
	}
	rows.print()
	if skills := extra.GetSkills(); len(skills) > 0 {
		heading("Skill options")
		for _, skill := range skills {
			rows.add(skill.GetLabel(), skill.GetValue(), skill.GetOwner())
		}
		rows.print()
	}
	c.Blank()
	c.Say("To change a setting:", cli.Dim)
	c.Say("  icebath config set <key> <value>", cli.Dim)
	c.Say("  icebath config edit", cli.Dim)
	c.Say("  /settings in the app", cli.Dim)
	c.Blank()
	return nil
}

// showSections prints each top-level section with its own settings and nested subsection settings.
func showSections(c *cli.Console, listed *configv1.ListResponse) {
	sections := map[string]*configv1.Section{}
	for _, section := range listed.GetSections() {
		sections[section.GetKey()] = section
	}
	// trail maps each section to its topmost listed ancestor and subsection title path.
	trail := func(key string) (string, []string) {
		var titles []string
		for sections[key] != nil && sections[key].GetParent() != "" && sections[sections[key].GetParent()] != nil {
			titles = append([]string{sections[key].GetTitle()}, titles...)
			key = sections[key].GetParent()
		}
		return key, titles
	}
	rows := map[string]*table{}
	for _, setting := range listed.GetSettings() {
		// Skill variables appear under their own heading.
		if setting.GetInternal() || setting.GetSection() == skillsconfig.Values {
			continue
		}
		top, under := trail(setting.GetSection())
		if len(under) > 0 && setting.GetSource() == configv1.Source_SOURCE_DEFAULT {
			continue
		}
		if rows[top] == nil {
			rows[top] = &table{c: c}
		}
		rows[top].add(strings.Join(append(under, setting.GetTitle()), " › "), setting.GetShown(), tag(setting))
	}
	for _, section := range listed.GetSections() {
		if (section.GetParent() != "" && sections[section.GetParent()] != nil) || rows[section.GetKey()] == nil {
			continue
		}
		c.Blank()
		c.Say(section.GetTitle(), cli.Cyan, cli.Bold)
		rows[section.GetKey()].print()
	}
}
