package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// skillVerb runs a /skills verb that shows a skill, turns skills on or off, or trusts a project folder, through the verb layer
// SkillsService shares, reporting false when verb is not one of them.
func (c *commands) skillVerb(ctx context.Context, call *slash.Call, verb string, given slash.Given) (string, bool, error) {
	// Who may turn skills on or off or trust a folder is the command's rules (skillsWho).
	switch verb {
	case "show", "enable", "disable", "trust", "untrust":
	default:
		return "", false, nil
	}
	said, err := c.managed(ctx, call, verb, given)
	return said, true, err
}

// managed runs one verb skillVerb names.
func (c *commands) managed(ctx context.Context, call *slash.Call, verb string, given slash.Given) (string, error) {
	if verb == "show" {
		name, err := given.One("Specify one skill to show.")
		if err != nil {
			return "", err
		}
		scope, err := c.profile(ctx, call)
		if err != nil {
			return "", err
		}
		shown, err := c.verbs.Show(ctx, scope, name, here(call), c.taken(scope.Config))
		if err != nil {
			return "", err
		}
		return described(shown, call), nil
	}
	lowers := verb == "enable" || verb == "trust"
	// Turning a skill on or trusting a folder gives the agent instructions it did not have, so a sender who may not lower a protection
	// is refused, under the rule that also guards /skills approval off. Turning skills off and taking trust back stay open to such a
	// sender.
	if why := tools.GuardOf(ctx); lowers && why != "" {
		return "", errors.New(why)
	}
	// SkillsService holds Toggle and Trust to CanLower in either direction, and so does the command.
	if err := coreserver.Demand(ctx, coreserver.CanLower, "/skills "+verb); err != nil {
		return "", err
	}
	scope, err := c.profile(ctx, call)
	if err != nil {
		return "", err
	}
	switch verb {
	case "trust", "untrust":
		if len(given.Words) > 1 {
			return "", given.Wrong("Specify one folder, or leave it out to use the git repository this session's folder is in.")
		}
		trusted := c.verbs.Trust(scope, given.Rest(0), verb == "untrust")
		if !trusted.GetOk() {
			return "", errors.New(cmp.Or(trusted.GetSaid(), "The folder could not be "+verb+"ed."))
		}
		if !trusted.GetChanged() {
			return trusted.GetSaid(), nil
		}
		return trusted.GetSaid() + "\n" + c.finish(ctx, call, given.Has("now")), nil
	}
	state := "off"
	if verb == "enable" {
		state = "on"
	}
	if len(given.Words) == 0 {
		return "", given.Wrong("Specify the skills to turn " + state + ".")
	}
	surface := ""
	if given.Has("here") {
		if surface = here(call); surface == "" {
			return "", fmt.Errorf("This session belongs to no client app, so --here cannot narrow the change to one app. Leave out --here "+
				"to turn the skills %s everywhere.", state)
		}
	}
	toggled, err := c.verbs.Toggle(scope, given.Words, verb == "enable", surface)
	if err != nil {
		return "", err
	}
	if len(toggled.GetChanged()) == 0 {
		return toggled.GetSaid(), nil
	}
	return toggled.GetSaid() + "\n" + c.finish(ctx, call, given.Has("now")), nil
}

// here returns the name skills.Surfaces gives the caller's app, or "" when the caller is on no app that skills.Surfaces lists.
func here(call *slash.Call) string {
	client := call.Caller()
	for _, name := range []string{client.Surface, client.Of()} {
		app := skills.SurfaceOf(name)
		if app != "" && slices.ContainsFunc(skills.Surfaces, func(known skills.Surface) bool { return known.Name == app }) {
			return app
		}
	}
	return ""
}

// Words for where a skill comes from, built on first use.
var origins = sync.OnceValue(func() map[string]string {
	return map[string]string{"hub": "Installed from the skills hub", "local": "A local skill", "project": "A project skill",
		"create_dir": "Made in the folder for new skills", "external": "Loaded from a folder skills.external_dirs lists",
		"plugin": "Brought by a plugin"}
})

// provenance words where skill comes from and how far it is trusted.
func provenance(skill *skillsv1.Skill) string {
	switch source := skill.GetSource(); {
	case source == "builtin" && skill.GetModified():
		return "A built-in skill you edited, which updates leave alone."
	case source == "builtin":
		return "A built-in skill."
	case source == "hub":
		return origins()[source] + ", trusted as " + skill.GetTrust() + "."
	case origins()[source] != "":
		return origins()[source] + "."
	}
	return "Source: " + skill.GetSource() + "."
}

// standing words where skill is on and off, seen from the app the caller's client runs in.
func standing(skill *skillsv1.Skill, call *slash.Call) string {
	titles := map[string]string{}
	for _, known := range skills.Surfaces {
		titles[known.Name] = "the " + strings.ToLower(known.Title)
	}
	var away []string
	app := here(call)
	for _, name := range skill.GetDisabledOn() {
		if name != app {
			away = append(away, cmp.Or(titles[name], name))
		}
	}
	switch skill.GetShown() {
	case skills.AlwaysOn:
		return "Always on, because the agent's instructions rely on it."
	case skills.Off:
		return "Off in every app. /skills enable " + skill.GetName() + " turns it on."
	case skills.OffHere:
		return "Off in this app, and on in the others. /skills enable " + skill.GetName() + " --here turns it on here."
	case skills.On:
		if len(away) > 0 {
			return "On here, and off in " + strs.And(away) + "."
		}
		return "On."
	}
	return skill.GetShown() + "."
}

// used words how often the agent used, read and changed skill, and when it last did.
func used(skill *skillsv1.Skill) string {
	var parts []string
	for _, count := range []struct {
		verb string
		n    int64
	}{{"used", skill.GetUseCount()}, {"read", skill.GetViewCount()}, {"changed", skill.GetPatchCount()}} {
		if count.n > 0 {
			parts = append(parts, count.verb+" "+strs.Count(int(count.n), "time"))
		}
	}
	if len(parts) == 0 {
		return "The agent has not used it yet."
	}
	said := "The agent " + strs.And(parts)
	if last := skill.GetLastActivity(); last != nil {
		if when := strs.Relative(last.AsTime()); when != "" {
			said += ", last " + when
		}
	}
	return said + "."
}

// described words SkillsService.Show's answer about a skill, for /skills show.
func described(shown *skillsv1.ShowResponse, call *slash.Call) string {
	skill := shown.GetSkill()
	var t transcript
	head := "**" + skill.GetName() + "**"
	if command := skill.GetCommand(); command != "" {
		head += " `/" + command + "`"
	}
	if title := skill.GetCategoryTitle(); title != "" {
		head += " in " + title
	}
	t.add("%s", head)
	if description := strs.Line(skill.GetDescription()); description != "" {
		t.add("%s", strs.Sentence(description))
	}
	t.add("%s", standing(skill, call))
	t.add("%s", provenance(skill))
	if note := skill.GetCommandNote(); note != "" {
		t.add("%s.", note)
	}
	t.add("%s", used(skill))
	switch {
	case skill.GetPinned() && skill.GetLocked():
		t.add("Pinned, so the curator keeps it, and locked, so the agent cannot change it.")
	case skill.GetPinned():
		t.add("Pinned, so the curator keeps it.")
	case skill.GetLocked():
		t.add("Locked, so the agent cannot change it.")
	}
	switch skill.GetState() {
	case "stale":
		t.add("Unused for a long time, so the curator marked it stale.")
	case "archived":
		t.add("Unused for a long time, so the curator archived it.")
	}
	switch shown.GetReadiness() {
	case skills.SetupNeeded:
		t.add("It needs setup before it works. %s", strs.Full(shown.GetSetupNote()))
	case skills.Unsupported:
		t.add("It does not run on the server's platform.")
	}
	for _, set := range skill.GetPythonSets() {
		switch {
		case set.GetUnsupported() != "":
			t.add("Its scripts require %s, which cannot be installed here: %s", set.GetTitle(), strs.Full(set.GetUnsupported()))
		case set.GetInstalled():
			t.add("Its scripts require %s, which is installed.", set.GetTitle())
		default:
			t.add("Its scripts require %s, which is not installed. Install it with your icebath client.", set.GetTitle())
		}
	}
	if tags := shown.GetTags(); len(tags) > 0 {
		t.add("Tags: %s.", strings.Join(tags, ", "))
	}
	if related := shown.GetRelated(); len(related) > 0 {
		t.add("Related skills: %s.", strings.Join(related, ", "))
	}
	if files := shown.GetFiles(); len(files) > 0 {
		t.add("Files: %s.", strings.Join(files, ", "))
	}
	if blueprint := shown.GetBlueprint(); blueprint != nil {
		job := "It offers a scheduled job that runs " + blueprint.GetSchedule()
		if deliver := blueprint.GetDeliver(); deliver != "" {
			job += " and delivers to " + deliver
		}
		t.add("%s.", job)
	} else if failed := shown.GetBlueprintError(); failed != "" {
		t.add("Its scheduled job cannot be read: %s", strs.Full(failed))
	}
	for _, f := range shown.GetFindings() {
		t.add("- %s %s: %s", f.GetSeverity(), f.GetRule(), strs.Sentence(f.GetMessage()))
	}
	where := skill.GetPath()
	if dir := shown.GetDir(); dir != "" {
		where = dir
	}
	t.add("Path: %s", where)
	if content := strings.TrimSpace(shown.GetContent()); content != "" {
		t.add("\n```markdown\n%s\n```", content)
	}
	return t.String()
}
