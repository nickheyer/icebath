package server

import (
	"cmp"
	"context"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs lists and shows skills, turns them on and off, trusts project folders, and lists, saves, renames and deletes bundles. It is the
// one layer behind SkillsService and the skills slash commands, so a client program and a typed command get the same result. Its
// errors are plain: a missing skill or bundle is fs.ErrNotExist, a bundle name in use is fs.ErrExist, and a bundle that cannot be made
// is fs.ErrInvalid.
type Verbs struct {
	// Skills hub client that trusts and untrusts project folders
	hub *hub.Hub
	// Terminal registry used to detect whether profile commands run remotely
	terminal *terminal.Registry
}

// NewVerbs returns the verbs over skillsHub, with backends telling whether a profile's commands run on another computer.
func NewVerbs(skillsHub *hub.Hub, backends *terminal.Registry) *Verbs {
	return &Verbs{hub: skillsHub, terminal: backends}
}

// missing is a skill lookup that found nothing. It is fs.ErrNotExist.
type missing struct{ text string }

func (m missing) Error() string        { return m.text }
func (m missing) Is(target error) bool { return target == fs.ErrNotExist }

// Converts a skill's required Python environments into RPC status messages.
func pythonSets(read func(skills.Frontmatter) []skills.PythonSet, fm skills.Frontmatter) []*skillsv1.PythonSet {
	var out []*skillsv1.PythonSet
	for _, set := range read(fm) {
		out = append(out, &skillsv1.PythonSet{Name: set.Name, Title: set.Title, Installed: set.Python != "", Unsupported: set.Unsupported})
	}
	return out
}

// Returns the source and trust level for a skill entry.
func source(e skills.Entry, lock *skills.Lock, manifest map[string]bool) (string, string) {
	if entry := lock.Installed[e.Load]; entry != nil {
		return "hub", cmp.Or(entry.Trust, "community")
	}
	switch e.Tier {
	case skills.TierProject:
		return "project", "project"
	case skills.TierCreate:
		return "create_dir", "local"
	case skills.TierExternal:
		return "external", "external"
	}
	if manifest[e.Load] {
		return "builtin", "builtin"
	}
	return "local", "local"
}

// List returns the skills of scope with their state on surface, given by any name skills.SurfaceOf accepts, and the profile facts a
// client shows beside them. taken reports the slash command names that built-in commands use.
func (v *Verbs) List(scope *skills.Scope, surface string, taken skills.Taken) (*skillsv1.ListResponse, error) {
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return nil, err
	}
	builtin, modified, err := scope.Tracked()
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, name := range modified {
		changed[name] = true
	}
	usage, err := scope.Usage()
	if err != nil {
		return nil, err
	}
	commands := scope.Commands(taken)
	global := disabled(scope, "")
	perSurface := map[string]map[string]bool{}
	response := &skillsv1.ListResponse{CreateDir: scope.CreateDisplay(), SkillsDir: scope.Dir(), Trusted: scope.TrustedWritten(),
		Secrets: int32(len(scope.VariableSettings())), Values: int32(len(scope.ConfigSettings()))}
	if held, _, err := scope.Queue().List(); err == nil {
		response.Waiting = int32(len(held))
	}
	for _, known := range skills.Surfaces {
		perSurface[known.Name] = disabled(scope, known.Name)
		response.Surfaces = append(response.Surfaces, &skillsv1.Surface{Name: known.Name, Title: known.Title})
	}
	project, trusted, held := scope.Project()
	response.Project, response.ProjectTrusted, response.ProjectSkills = project, trusted, int32(held)
	response.OptedOut = fsx.Exists(scope.OptOutMarker())
	if backend, err := v.terminal.Host().Configured(scope.Config); err == nil && backend.Remote {
		response.Remote = backend.Title
	}
	// Precompute surface state and Python environment availability once per listing.
	standing := scope.Standing(surface)
	sets := scope.PythonSetsOnce()
	for _, e := range scope.Loadable(true) {
		row := rowOf(e, lock, builtin, changed, usage, commands, taken, global, perSurface)
		row.Shown = standing.State(e.Load, e.Name)
		row.PythonSets = pythonSets(sets, e.Frontmatter)
		response.Skills = append(response.Skills, row)
	}
	for _, p := range scope.Plugins() {
		if !skills.Supported(p.Frontmatter) {
			continue
		}
		name := p.Qualified()
		row := &skillsv1.Skill{Name: name, Description: p.Description, Category: "plugin", CategoryTitle: skills.CategoryTitle("plugin"), Source: "plugin",
			Trust: "plugin", Enabled: !global[name], Path: p.Path, Shown: standing.State(name, name), PythonSets: pythonSets(sets, p.Frontmatter)}
		for _, known := range skills.Surfaces {
			if perSurface[known.Name][name] {
				row.DisabledOn = append(row.DisabledOn, known.Name)
			}
		}
		if _, ok := commands[strings.ToLower(name)]; ok {
			row.Command = strings.ToLower(name)
		}
		response.Skills = append(response.Skills, row)
	}
	response.Categories = categories(response.Skills)
	about := scope.CategoryAbouts()
	for _, category := range response.Categories {
		category.About = about(category.GetName())
	}
	return response, nil
}

// Groups skills into sorted categories (uncategorized last) with enabled counts.
func categories(rows []*skillsv1.Skill) []*skillsv1.Category {
	byName := map[string]*skillsv1.Category{}
	for _, row := range rows {
		category := byName[row.GetCategory()]
		if category == nil {
			category = &skillsv1.Category{Name: row.GetCategory(), Title: row.GetCategoryTitle()}
			byName[row.GetCategory()] = category
		}
		category.Total++
		if shown := row.GetShown(); shown == skills.On || shown == skills.AlwaysOn {
			category.On++
		}
	}
	out := slices.Collect(maps.Values(byName))
	slices.SortFunc(out, func(a, b *skillsv1.Category) int {
		switch {
		case a.GetName() == "":
			return 1
		case b.GetName() == "":
			return -1
		}
		return strings.Compare(a.GetTitle(), b.GetTitle())
	})
	for _, category := range out {
		category.State = skills.CategoryState(int(category.GetOn()), int(category.GetTotal()))
	}
	return out
}

// Returns the set of disabled skill names globally or for a single surface of skills.Surfaces.
func disabled(scope *skills.Scope, surface string) map[string]bool {
	if surface == "" {
		return namesSet(scope.Config.GetStringSlice(skillsconfig.Disabled))
	}
	table, _ := scope.Config.Get(skillsconfig.PlatformDisabled).(map[string]any)
	switch list := table[surface].(type) {
	case []any:
		out := map[string]bool{}
		for _, item := range list {
			if name, ok := item.(string); ok {
				out[strings.TrimSpace(name)] = true
			}
		}
		return out
	case []string:
		return namesSet(list)
	case string:
		return map[string]bool{strings.TrimSpace(list): true}
	}
	return map[string]bool{}
}

func namesSet(names []string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		out[strings.TrimSpace(name)] = true
	}
	return out
}

// rowOf builds a loadable skill's listing entry, leaving its state on the surface asked about to the caller.
func rowOf(e skills.Entry, lock *skills.Lock, builtin, modified map[string]bool, usage map[string]*skills.Record, commands map[string]skills.Command,
	taken skills.Taken, global map[string]bool, perSurface map[string]map[string]bool) *skillsv1.Skill {
	src, trust := source(e, lock, builtin)
	row := &skillsv1.Skill{
		Name:          e.Load,
		Description:   strs.Line(e.Description),
		Category:      e.Category,
		CategoryTitle: skills.CategoryTitle(e.Category),
		Source:        src,
		Trust:         trust,
		Enabled:       skills.Essential(e.Load) || !global[e.Load] && !global[e.Name],
		Path:          e.Path,
		Essential:     skills.Essential(e.Load),
		Modified:      modified[e.Load],
	}
	for _, surface := range skills.Surfaces {
		if perSurface[surface.Name][e.Load] || perSurface[surface.Name][e.Name] {
			row.DisabledOn = append(row.DisabledOn, surface.Name)
		}
	}
	slug := skills.Slug(e.Name)
	if command, ok := commands[slug]; ok && command.Name == e.Name {
		row.Command = slug
	} else if slug != "" && taken != nil && taken(slug) {
		row.CommandNote = "Slash command /" + slug + " conflicts with another command"
	} else if slug != "" && row.Enabled {
		row.CommandNote = "Slash command /" + slug + " conflicts with another skill"
	}
	if record := usage[e.Load]; record != nil {
		row.UseCount, row.ViewCount, row.PatchCount = record.UseCount, record.ViewCount, record.PatchCount
		row.State, row.Pinned, row.Locked = record.State, record.Pinned, record.Locked
		if at, err := time.Parse(time.RFC3339Nano, record.Activity()); err == nil {
			row.LastActivity = timestamppb.New(at)
		}
	}
	return row
}

// Show returns the skill name of scope in the form the agent loads: its listing entry with its state on surface, its content after
// template expansion, its files, readiness, scheduled job and advisory findings. A skill that does not exist is fs.ErrNotExist.
func (v *Verbs) Show(ctx context.Context, scope *skills.Scope, name, surface string, taken skills.Taken) (*skillsv1.ShowResponse, error) {
	// Inspect skill metadata without installing missing dependencies.
	scope.Peek = true
	view := scope.View(ctx, name, "", false)
	if !view.OK() {
		return nil, missing{view.Text("error")}
	}
	response := &skillsv1.ShowResponse{
		Skill:     &skillsv1.Skill{Name: view.Text("name"), Description: textOf(view["description"])},
		Content:   view.Text("content"),
		Dir:       view.Text("skill_dir"),
		Readiness: view.Text("readiness_status"),
		SetupNote: view.Text("setup_note"),
	}
	response.Tags, _ = view["tags"].([]string)
	response.Related, _ = view["related_skills"].([]string)
	if linked, ok := view["linked_files"].(map[string][]string); ok {
		for _, group := range []string{"references", "templates", "assets", "scripts"} {
			response.Files = append(response.Files, linked[group]...)
		}
	}
	listed, err := v.List(scope, surface, taken)
	if err != nil {
		return nil, err
	}
	for _, row := range listed.GetSkills() {
		if row.GetName() == name || row.GetName() == response.Skill.GetName() {
			response.Skill = row
			break
		}
	}
	skillMD := filepath.Join(response.GetDir(), "SKILL.md")
	if response.GetDir() == "" {
		skillMD = response.Skill.GetPath()
	}
	if response.GetDir() != "" {
		blueprint, err := scope.Blueprint(filepath.Base(response.GetDir()))
		switch {
		case err != nil:
			response.BlueprintError = err.Error()
		case blueprint != nil:
			response.Blueprint = &skillsv1.Blueprint{Schedule: blueprint.Schedule, Deliver: blueprint.Deliver, NoAgent: blueprint.NoAgent, Toolsets: blueprint.Toolsets}
			if blueprint.Prompt != nil {
				response.Blueprint.Prompt = *blueprint.Prompt
			}
			if blueprint.Model != nil {
				response.Blueprint.Model = *blueprint.Model
			}
			if blueprint.Provider != nil {
				response.Blueprint.Provider = *blueprint.Provider
			}
		}
	}
	if findings, err := skills.LintFile(skillMD, skills.IndexWidth(scope.Config)); err == nil {
		for _, f := range findings {
			response.Findings = append(response.Findings, &skillsv1.Finding{Severity: f.Severity, Rule: f.Rule, Message: f.Message})
		}
	}
	return response, nil
}

func textOf(v any) string {
	text, _ := v.(string)
	return text
}

// Toggle turns the skills names of scope on or off everywhere, or with surface set only for that surface, given by any name
// skills.SurfaceOf accepts, and says what changed and what still keeps a skill off.
func (v *Verbs) Toggle(scope *skills.Scope, names []string, enabled bool, surface string) (*skillsv1.ToggleResponse, error) {
	surface = skills.SurfaceOf(surface)
	changed, err := scope.SetDisabled(names, enabled, surface)
	if err != nil {
		return nil, err
	}
	scope.Platform = surface
	off := scope.Disabled()
	response := &skillsv1.ToggleResponse{Changed: changed,
		Said: turned(names, enabled, surface, changed) + stillOff(scope, names, enabled, surface)}
	for _, e := range scope.Loadable(true) {
		if off[e.Load] || off[e.Name] {
			response.Disabled++
		} else {
			response.Enabled++
		}
	}
	return response, nil
}

// Formats a summary message describing which skills were enabled or disabled.
func turned(names []string, enabled bool, surface string, changed []string) string {
	state, place := "off", ""
	if enabled {
		state = "on"
	}
	for _, known := range skills.Surfaces {
		if known.Name == surface {
			place = " in the " + strings.ToLower(known.Title)
		}
	}
	switch {
	case len(names) == 1 && len(changed) == 0:
		return names[0] + " is already " + state + place + "."
	case len(names) == 1:
		return names[0] + " is now " + state + place + "."
	case len(changed) == 0:
		return "Those skills are already " + state + place + "."
	}
	return "Turned " + state + " " + strs.Count(len(changed), "skill") + place + ": " + strs.And(changed) + "."
}

// stillOff notes the newly enabled skills a global or per-app disable rule still keeps off, or is empty.
func stillOff(scope *skills.Scope, names []string, enabled bool, surface string) string {
	if !enabled {
		return ""
	}
	among := func(off map[string]bool) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			return off[strings.TrimSpace(name)] && !skills.Essential(strings.TrimSpace(name))
		})
	}
	if surface != "" {
		switch {
		case !among(disabled(scope, "")):
			return ""
		case len(names) == 1:
			return " However, it remains disabled globally."
		}
		return " However, some remain disabled globally."
	}
	var places []string
	for _, known := range skills.Surfaces {
		if among(disabled(scope, known.Name)) {
			places = append(places, "the "+strings.ToLower(known.Title))
		}
	}
	switch {
	case len(places) == 0:
		return ""
	case len(names) == 1:
		return " However, it remains disabled specifically in " + strs.And(places) + "."
	}
	return " However, some remain disabled specifically in " + strs.And(places) + "."
}

// Trust trusts the project folder path, or the git repository the folder of scope is in when path is empty, for its project skills, or
// with untrust takes that trust back, and says what it found and did.
func (v *Verbs) Trust(scope *skills.Scope, path string, untrust bool) *skillsv1.TrustResponse {
	response := &skillsv1.TrustResponse{}
	result, ok := v.hub.Trust(scope, path, !untrust, func(l hub.Line) { response.Lines = append(response.Lines, line(l)) })
	response.Ok, response.Changed = ok, ok && result.Changed
	switch {
	case !ok:
		for _, l := range response.GetLines() {
			response.Said = strings.TrimSpace(response.Said + " " + l.GetText())
		}
	case untrust && result.Changed:
		response.Said = "Untrusted " + result.Root + ". Project skills in this folder will not load."
	case untrust:
		response.Said = result.Root + " was not trusted, so nothing changed."
	case !result.Changed:
		response.Said = result.Root + " is already trusted."
	case result.Skills == 0:
		response.Said = "Trusted " + result.Root + ". It has no project skills yet."
	case result.Skills == 1:
		response.Said = "Trusted " + result.Root + ". Its project skill will load in sessions for this directory."
	default:
		response.Said = "Trusted " + result.Root + ". Its " + strs.Count(result.Skills, "project skill") + " will load in sessions for this directory."
	}
	return response
}

// bundleOf converts b to its RPC message. Its command note says why its slash command does not run, when a skill in commands or a
// built-in command that taken reports has the same name.
func bundleOf(b skills.Bundle, commands map[string]skills.Command, taken skills.Taken) *skillsv1.Bundle {
	out := &skillsv1.Bundle{Name: b.Name, Slug: b.Slug, Skills: b.Skills, Path: b.Path, Description: b.Description, Instruction: b.Instruction}
	if command, ok := commands[b.Slug]; ok {
		out.CommandNote = "Slash command /" + b.Slug + " conflicts with the skill " + command.Name
	} else if taken != nil && taken(b.Slug) {
		out.CommandNote = "Slash command /" + b.Slug + " conflicts with another command"
	}
	return out
}

// Bundles returns the bundles of scope ordered by slash command and the folder that holds them, each with a note when its slash
// command does not run.
func (v *Verbs) Bundles(scope *skills.Scope, taken skills.Taken) (*skillsv1.BundlesResponse, error) {
	list, err := scope.BundleList()
	if err != nil {
		return nil, err
	}
	commands := scope.Commands(taken)
	response := &skillsv1.BundlesResponse{Dir: scope.BundlesDir()}
	for _, b := range list {
		response.Bundles = append(response.Bundles, bundleOf(b, commands, taken))
	}
	return response, nil
}

// SaveBundle creates a bundle of scope, replaces the bundle that holds its slash command when save.Overwrite is set, or renames the
// bundle save.From to it in one locked step (skills.Scope.SaveBundle), and returns the bundle as saved.
func (v *Verbs) SaveBundle(ctx context.Context, scope *skills.Scope, save skills.Saving, taken skills.Taken) (*skillsv1.Bundle, error) {
	saved, err := scope.SaveBundle(ctx, save)
	if err != nil {
		return nil, err
	}
	return bundleOf(saved, scope.Commands(taken), taken), nil
}

// DeleteBundle deletes the bundle of scope given by name, its name or its slash command, and returns the removed file's path.
func (v *Verbs) DeleteBundle(ctx context.Context, scope *skills.Scope, name string) (string, error) {
	return scope.DeleteBundle(ctx, name)
}
