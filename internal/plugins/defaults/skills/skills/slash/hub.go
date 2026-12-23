package slash

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// skillsUsage lists the /skills verbs offered for completion.
const skillsUsage = "[browse|search|install|inspect|list|show|enable|disable|trust|untrust|check|update|audit|uninstall|modified|diff|" +
	"reset|publish|snapshot|tap|opt-out|opt-in|repair-official|pending|approve|reject|approval]"

// skillsGuide describes every /skills verb.
const skillsGuide = "**/skills** browses the skills hub, manages installed skills, and reviews skill changes waiting for approval.\n\n" +
	"- `browse [--source S] [--page N] [--size N]` lists hub skills page by page, official ones first\n" +
	"- `search <query> [--source S] [--limit N] [--json]` searches the hub registries\n" +
	"- `install <identifier or URL> [--name N] [--category C] [--force] [--now]` installs a skill after a security scan\n" +
	"- `inspect <identifier>` previews a hub skill without installing it\n" +
	"- `list [--source hub|builtin|local] [--enabled-only]` lists installed skills\n" +
	"- `show <skill>` shows a skill in the form the agent loads: where it is on, where it comes from, its files and its instructions\n" +
	"- `enable <skill>... [--here] [--now]` and `disable <skill>... [--here] [--now]` turn skills on or off in every app, or with " +
	"--here only in the app you send the command from\n" +
	"- `trust [<folder>] [--now]` loads a folder's project skills, by default the project skills in the git repository this " +
	"session's folder is in, and `untrust [<folder>] [--now]` stops loading them\n" +
	"- `check [name]` checks hub skills for upstream updates\n" +
	"- `update [name] [--force]` updates hub skills, keeping your local edits unless forced\n" +
	"- `audit [name] [--deep]` scans hub skills for security problems again\n" +
	"- `uninstall <name> [--now]` removes a hub skill\n" +
	"- `modified [--json]` lists built-in skills you edited, which updates leave alone\n" +
	"- `diff <name>` compares your copy of a built-in skill with the shipped one, and `diff <id>` previews a pending change\n" +
	"- `reset <name> [--restore] [--now]` stops marking a built-in skill as edited, and --restore also puts the shipped copy back\n" +
	"- `publish <path> [--to github|clawhub] [--repo owner/repo]` publishes a skill\n" +
	"- `snapshot export <file>` and `snapshot import <file> [--force]` save and reinstall your hub skills and taps\n" +
	"- `tap [list]`, `tap add <owner/repo> [path]` and `tap remove <owner/repo>` manage GitHub skill taps\n" +
	"- `opt-out [--remove] [--dry]` stops seeding built-in skills, and `opt-in [--sync]` resumes it\n" +
	"- `repair-official [name] [--restore]` records official skills already in the profile as hub installs\n" +
	"- `pending`, `approve <id|all>`, `reject <id|all>` and `approval on|off` handle skill changes waiting for approval\n\n" +
	"Installing, removing and changing skills, turning them on or off and trusting folders reach new sessions. Add --now to rebuild " +
	"this session's system prompt right away, which drops its prompt cache."

// skillsOptions lists the options each /skills verb accepts, built on first use.
var skillsOptions = sync.OnceValue(func() map[string]slash.Options {
	return map[string]slash.Options{
		"browse":          {Values: "source page size"},
		"search":          {Flags: "json", Values: "source limit"},
		"install":         {Flags: "force now", Values: "name category"},
		"list":            {Flags: "enabled-only enabled", Values: "source"},
		"enable":          {Flags: "here now"},
		"disable":         {Flags: "here now"},
		"trust":           {Flags: "now"},
		"untrust":         {Flags: "now"},
		"update":          {Flags: "force"},
		"audit":           {Flags: "deep"},
		"uninstall":       {Flags: "now"},
		"reset":           {Flags: "restore now"},
		"modified":        {Flags: "json"},
		"list-modified":   {Flags: "json"},
		"publish":         {Values: "to repo"},
		"snapshot":        {Flags: "force now"},
		"opt-out":         {Flags: "remove dry"},
		"opt-in":          {Flags: "sync"},
		"repair-official": {Flags: "restore"},
	}
})

// transcript gathers hub output lines as Markdown for a slash reply.
type transcript struct {
	lines []string
}

// say records one hub output line, bolding headings and marking problems.
func (t *transcript) say(l hub.Line) {
	text := strings.TrimRight(l.Text, " \t\r\n")
	switch trimmed := strings.TrimSpace(text); {
	case trimmed == "":
	case l.Tone == hub.Heading:
		text = "**" + trimmed + "**"
	case l.Tone == hub.Bad:
		text = "✗ " + trimmed
	case l.Tone == hub.Warn:
		text = "⚠ " + trimmed
	}
	t.lines = append(t.lines, text)
}

// add appends formatted text to the transcript.
func (t *transcript) add(format string, args ...any) {
	if len(args) > 0 {
		format = fmt.Sprintf(format, args...)
	}
	t.lines = append(t.lines, format)
}

func (t *transcript) String() string {
	return strings.TrimSpace(strings.Join(t.lines, "\n"))
}

// number parses text as a positive integer, falling back to fallback when it is empty or not a number.
func number(text string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && n > 0 {
		return n
	}
	return fallback
}

// hubVerb runs a /skills hub or built-in skill verb, reporting false when verb is not one of them.
func (c *commands) hubVerb(ctx context.Context, call *slash.Call, verb string, given slash.Given) (string, bool, error) {
	run := map[string]func(context.Context, *slash.Call, *skills.Scope, slash.Given) (string, error){
		"browse": c.browse, "search": c.search, "install": c.install, "inspect": c.inspect, "list": c.listed, "check": c.check,
		"update": c.update, "audit": c.audit, "uninstall": c.uninstall, "reset": c.reset, "modified": c.modified,
		"list-modified": c.modified, "publish": c.publish, "snapshot": c.snapshot, "tap": c.tap, "opt-out": c.optOut,
		"opt-in": c.optIn, "repair-official": c.repair,
	}[verb]
	if run == nil {
		return "", false, nil
	}
	// Who may change what a profile runs, or write files on the server's computer, is the command's rules (skillsWho).
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", true, err
	}
	said, err := run(ctx, call, scope, given)
	return said, true, err
}

// skillsWho keeps the /skills verbs that change what a profile runs, or write files on the server's computer, to icebath's clients:
// a chat app may browse and preview the hub and show skills. A verb whose SkillsService procedure holds its caller to a capability
// (Guards) holds the caller to it too, and so does turning approval off.
func skillsWho() []slash.Who {
	return []slash.Who{
		{Verbs: []string{"install", "update", "uninstall", "reset", "publish", "repair-official", "opt-in", "opt-out", "tap *", "snapshot"},
			Except: []string{"tap list ...", "snapshot export - ...", "opt-out ... --dry ..."}, Callers: slash.Clients,
			Because: "changes this profile's skills or files"},
		{Verbs: []string{"enable", "disable"}, Callers: slash.Clients, Because: "changes which skills this profile loads"},
		{Verbs: []string{"trust", "untrust"}, Callers: slash.Clients, Because: "changes which project folders this profile loads skills from"},
		{Verbs: []string{"install", "tap *"}, Except: []string{"tap list ..."}, Grant: coreserver.CanLower,
			Because: "changes this profile's skills or files"},
		{Verbs: []string{"update", "uninstall", "reset", "repair-official", "snapshot import"}, Grant: coreserver.CanLock,
			Because: "changes this profile's skills or files"},
		// Turning approval off lets the agent change skills unasked, which a write of skills.write_approval through ConfigService.Set
		// holds to CanLower. Turning it on is open to every caller.
		{Verbs: []string{"approval *", "mode *"}, Except: []string{"approval on ...", "approval true ...", "approval yes ...",
			"mode on ...", "mode true ...", "mode yes ..."}, Grant: coreserver.CanLower, Because: "lets the agent change skills without asking"},
	}
}

// finish tells how an installed skills change reaches sessions, rebuilding this session's system prompt when now is set.
func (c *commands) finish(ctx context.Context, call *slash.Call, now bool) string {
	if !now {
		return "The change reaches new sessions. Add --now to rebuild this session's system prompt right away, which drops its prompt cache."
	}
	if err := c.prompts.Refresh(ctx, call.Config, call.SessionID); err != nil {
		return "The change reaches new sessions, but this session's system prompt could not be rebuilt: " + strs.Sentence(err.Error())
	}
	return "Rebuilt this session's system prompt, so the change applies now."
}

// row formats one hub skill as a Markdown list item.
func row(m hub.Meta, installed map[string]bool) string {
	line := fmt.Sprintf("- `%s` %s", m.Identifier, cmp.Or(m.Name, m.Identifier))
	if description := strs.Line(m.Description); description != "" {
		line += ": " + strings.TrimSuffix(description, ".")
	}
	line += " (" + cmp.Or(m.Label(), m.Source)
	if m.Trust != "" {
		line += ", " + m.Trust
	}
	line += ")"
	if installed[m.Identifier] {
		line += " installed"
	}
	return line
}

func (c *commands) browse(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	source := cmp.Or(given.Value("source"), "all")
	page, err := c.hub.Browse(ctx, scope, number(given.Value("page"), 1), number(given.Value("size"), 20), source, false, nil)
	if err != nil {
		return "", err
	}
	if page.Total == 0 {
		return "No hub skills were found for source " + source + ".", nil
	}
	installed := c.hub.InstalledIDs(scope)
	var t transcript
	t.add("**Skills hub**, page %d of %d (%s, %d official)", page.Page, page.Pages, strs.Count(page.Total, "skill"), page.Official)
	for _, m := range page.Skills {
		t.add("%s", row(m, installed))
	}
	if len(page.Counts) > 0 {
		var counts []string
		for _, count := range page.Counts {
			counts = append(counts, fmt.Sprintf("%s %d", count.Source, count.N))
		}
		t.add("\nSources: %s.", strings.Join(counts, ", "))
	}
	if len(page.TimedOut) > 0 {
		t.add("Still loading: %s. Run the command again for their skills.", strings.Join(page.TimedOut, ", "))
	}
	if page.Page < page.Pages {
		t.add("Use `/skills browse --page %d` for the next page, and `/skills install <identifier>` to install one.", page.Page+1)
	}
	return t.String(), nil
}

func (c *commands) search(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	query := given.Rest(0)
	if query == "" {
		return "", given.Wrong("Specify what to search for.")
	}
	source := cmp.Or(given.Value("source"), "all")
	found, err := c.hub.Search(ctx, scope, query, source, number(given.Value("limit"), 25))
	if err != nil {
		return "", err
	}
	if given.Has("json") {
		if found == nil {
			found = []hub.Meta{}
		}
		data, err := json.MarshalIndent(found, "", "  ")
		if err != nil {
			return "", err
		}
		return "```json\n" + string(data) + "\n```", nil
	}
	if len(found) == 0 {
		return "No hub skills match " + strs.Typed(query) + ".", nil
	}
	installed := c.hub.InstalledIDs(scope)
	var t transcript
	t.add("**%s matching %s:**", strs.Count(len(found), "skill"), strs.Typed(query))
	for _, m := range found {
		t.add("%s", row(m, installed))
	}
	t.add("\nUse `/skills inspect <identifier>` to preview one, or `/skills install <identifier>` to install it.")
	return t.String(), nil
}

func (c *commands) install(ctx context.Context, call *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	identifier, err := given.One("Specify one skill identifier, name, or SKILL.md URL to install.")
	if err != nil {
		return "", err
	}
	var t transcript
	// Typing the command is consent, so installs never stop to confirm.
	attempt, err := c.hub.Stage(ctx, scope, hub.Install{Identifier: identifier, Category: given.Value("category"), Name: given.Value("name"),
		Force: given.Has("force"), Yes: true}, t.say)
	if err != nil {
		return "", err
	}
	outcome := attempt.Outcome
	if outcome == hub.Staged && attempt.Pending != nil {
		if outcome, err = c.hub.Commit(ctx, scope, attempt.Pending.ID, attempt.Pending.Category, t.say); err != nil {
			return "", err
		}
	}
	switch outcome {
	case hub.Installed:
		t.add("\n%s", c.finish(ctx, call, given.Has("now")))
	case hub.NeedsName:
		t.add("\nThis skill has no usable name. Run `/skills install %s --name <name>` with the name to install it under.", identifier)
	case hub.Failed:
		if attempt.Forceable {
			t.add("\nAdd --force to install it anyway. Dangerous findings still block the install.")
		}
	}
	return cmp.Or(t.String(), "Nothing was installed."), nil
}

func (c *commands) inspect(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	identifier, err := given.One("Specify one skill identifier to preview.")
	if err != nil {
		return "", err
	}
	var t transcript
	meta, preview, err := c.hub.Inspect(ctx, scope, identifier, t.say)
	if err != nil {
		return "", err
	}
	if meta == nil {
		return cmp.Or(t.String(), "No hub skill matches "+strs.Typed(identifier)+"."), nil
	}
	t.add("**%s** `%s`", cmp.Or(meta.Name, meta.Identifier), meta.Identifier)
	if description := strings.TrimSpace(meta.Description); description != "" {
		t.add("%s", description)
	}
	t.add("Source: %s. Trust: %s.", cmp.Or(meta.Label(), meta.Source), cmp.Or(meta.Trust, "community"))
	if len(meta.Tags) > 0 {
		t.add("Tags: %s.", strings.Join(meta.Tags, ", "))
	}
	for _, detail := range hub.Details(meta.Extra) {
		t.add("%s", detail)
	}
	if c.hub.InstalledIDs(scope)[meta.Identifier] {
		t.add("It is already installed.")
	}
	if preview = strings.TrimSpace(preview); preview != "" {
		t.add("\n```markdown\n%s\n```", preview)
	}
	return t.String(), nil
}

// installedSource returns the provenance group (hub, builtin, local) and display label of an installed skill.
func installedSource(e skills.Entry, lock *skills.Lock, builtin map[string]bool) (string, string, string) {
	if entry := lock.Installed[e.Load]; entry != nil {
		return "hub", cmp.Or(entry.Source, "hub"), cmp.Or(entry.Trust, "community")
	}
	if builtin[e.Load] {
		return "builtin", "builtin", "builtin"
	}
	switch e.Tier {
	case skills.TierProject:
		return "local", "project", "local"
	case skills.TierCreate:
		return "local", "create_dir", "local"
	case skills.TierExternal:
		return "local", "external", "local"
	}
	return "local", "local", "local"
}

func (c *commands) listed(_ context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	filter := strings.ToLower(cmp.Or(given.Value("source"), "all"))
	if !slices.Contains([]string{"all", "hub", "builtin", "local"}, filter) {
		return "", given.Wrong("--source must be hub, builtin, local, or all.")
	}
	enabledOnly := given.Has("enabled-only") || given.Has("enabled")
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return "", err
	}
	builtin, _, err := scope.Tracked()
	if err != nil {
		return "", err
	}
	disabled := scope.Disabled()
	taken := c.taken(scope.Config)
	entries := scope.Loadable(true)
	slices.SortStableFunc(entries, func(a, b skills.Entry) int {
		return cmp.Or(cmp.Compare(a.Category, b.Category), cmp.Compare(a.Load, b.Load))
	})
	counts := map[string]int{}
	on, off := 0, 0
	var t transcript
	title := "**Installed skills**"
	if enabledOnly {
		title = "**Enabled skills**"
	}
	t.add("%s", title)
	for _, e := range entries {
		group, label, trust := installedSource(e, lock, builtin)
		enabled := skills.Essential(e.Load) || !disabled[e.Load] && !disabled[e.Name]
		if filter != "all" && filter != group || enabledOnly && !enabled {
			continue
		}
		counts[group]++
		state := "on"
		if enabled {
			on++
		} else {
			off++
			state = "off"
		}
		line := "- `" + e.Load + "`"
		if e.Category != "" {
			line += " in " + e.Category
		}
		line += fmt.Sprintf(" (%s, %s) %s", label, trust, state)
		if slug := skills.Slug(e.Name); slug != "" && taken(slug) {
			line += ". It loads, but /" + slug + " belongs to another command"
		}
		t.add("%s", line)
	}
	tail := fmt.Sprintf("%d on, %d off", on, off)
	if enabledOnly {
		tail = fmt.Sprintf("%d on shown", on)
	}
	t.add("\n%d from the hub, %d built in, %d local. %s.", counts["hub"], counts["builtin"], counts["local"], tail)
	return t.String(), nil
}

func (c *commands) check(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	checks, err := c.hub.Check(ctx, scope, given.Rest(0))
	if err != nil {
		return "", err
	}
	if len(checks) == 0 {
		return "No hub skills to check.", nil
	}
	var t transcript
	t.add("**Skill updates**")
	available := 0
	var orphaned []string
	for _, check := range checks {
		t.add("- `%s` (%s): %s", check.Name, check.Source, strings.ReplaceAll(check.Status, "_", " "))
		switch check.Status {
		case "update_available":
			available++
		case "orphaned":
			orphaned = append(orphaned, check.Name)
		}
	}
	t.add("\n%s across %s.", strs.Agreeing(available, "update", "is available", "are available"), strs.Count(len(checks), "checked skill"))
	if len(orphaned) > 0 {
		t.add("Orphaned: %s. Their install records point at folders that are missing or replaced. Remove a stale record with "+
			"`/skills uninstall <name>`.", strings.Join(orphaned, ", "))
	}
	if available > 0 {
		t.add("Run `/skills update` to install the updates.")
	}
	return t.String(), nil
}

func (c *commands) update(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	var t transcript
	if _, err := c.hub.Update(ctx, scope, given.Rest(0), given.Has("force"), t.say); err != nil {
		return "", err
	}
	return cmp.Or(t.String(), "No hub skills to update."), nil
}

func (c *commands) audit(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	var t transcript
	if _, err := c.hub.Audit(ctx, scope, given.Rest(0), given.Has("deep"), t.say); err != nil {
		return "", err
	}
	return cmp.Or(t.String(), "No hub skills to audit."), nil
}

func (c *commands) uninstall(ctx context.Context, call *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	name, err := given.One("Specify one hub skill to uninstall.")
	if err != nil {
		return "", err
	}
	ok, message, err := c.hub.Uninstall(ctx, scope, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return message, nil
	}
	return strings.TrimSpace(message + "\n" + c.finish(ctx, call, given.Has("now"))), nil
}

func (c *commands) reset(ctx context.Context, call *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	name, err := given.One("Specify one built-in skill to reset. Add --restore to also put the shipped copy back.")
	if err != nil {
		return "", err
	}
	message, _, err := scope.Reset(ctx, name, given.Has("restore"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(message + "\n" + c.finish(ctx, call, given.Has("now"))), nil
}

func (c *commands) modified(_ context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	names, err := scope.Modified()
	if err != nil {
		return "", err
	}
	if given.Has("json") {
		if names == nil {
			names = []string{}
		}
		data, err := json.Marshal(names)
		if err != nil {
			return "", err
		}
		return "```json\n" + string(data) + "\n```", nil
	}
	if len(names) == 0 {
		return "You have not edited any built-in skills.", nil
	}
	var t transcript
	t.add("**%s you edited**, which updates leave alone:", strs.Count(len(names), "built-in skill"))
	for _, name := range names {
		t.add("- `%s`", name)
	}
	t.add("\nUse `/skills diff <name>` to compare one with the shipped copy, or `/skills reset <name> --restore` to take the shipped copy back.")
	return t.String(), nil
}

// bundledDiff renders the differences between the profile's copy of built-in skill name and the shipped version.
func bundledDiff(scope *skills.Scope, name string) (string, error) {
	diffs, err := scope.Diff(name)
	if err != nil {
		return "", err
	}
	if len(diffs) == 0 {
		return "Your copy of " + name + " matches the shipped version.", nil
	}
	var t transcript
	t.add("**%s differs from the shipped version in %s:**", name, strs.Count(len(diffs), "file"))
	for _, d := range diffs {
		switch d.Status {
		case "modified":
			t.add("\n`%s` modified\n```diff\n%s\n```", d.Path, strings.TrimRight(d.Diff, "\n"))
		default:
			t.add("\n`%s` %s", d.Path, d.Status)
		}
	}
	return t.String(), nil
}

func (c *commands) publish(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	path, err := given.One("Specify the folder of the skill to publish.")
	if err != nil {
		return "", err
	}
	to := strings.ToLower(cmp.Or(given.Value("to"), "github"))
	if to != "github" && to != "clawhub" {
		return "", given.Wrong("--to must be github or clawhub.")
	}
	var t transcript
	if _, err := c.hub.Publish(ctx, scope, path, to, given.Value("repo"), t.say); err != nil {
		return "", err
	}
	return cmp.Or(t.String(), "Nothing was published."), nil
}

// located resolves a file path typed in a session against the session's working directory.
func located(call *slash.Call, path string) string {
	path = fsx.ExpandHome(path)
	if !filepath.IsAbs(path) && call.Cwd != "" {
		path = filepath.Join(call.Cwd, path)
	}
	return filepath.Clean(path)
}

func (c *commands) snapshot(ctx context.Context, call *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	const usage = "Use /skills snapshot export <file> or /skills snapshot import <file>."
	if len(given.Words) != 2 {
		return "", given.Wrong(usage)
	}
	switch strings.ToLower(given.Words[0]) {
	case "export":
		snap, err := c.hub.Export(scope)
		if err != nil {
			return "", err
		}
		data, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			return "", err
		}
		counts := fmt.Sprintf("It lists %s and %s.", strs.Count(len(snap.Skills), "skill"), strs.Count(len(snap.Taps), "skill tap"))
		if given.Words[1] == "-" {
			return "```json\n" + string(data) + "\n```\n" + counts, nil
		}
		path := located(call, given.Words[1])
		if err := fsx.Write(path, append(data, '\n'), 0o644); err != nil {
			return "", fmt.Errorf("Failed to save the snapshot to %s: %s", path, strs.Sentence(err.Error()))
		}
		return "Saved the snapshot to " + path + ". " + counts, nil
	case "import":
		path := located(call, given.Words[1])
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("No snapshot file exists at %s.", path)
		}
		if err != nil {
			return "", fmt.Errorf("Failed to read the snapshot %s: %s", path, strs.Sentence(err.Error()))
		}
		var t transcript
		imported, err := c.hub.Import(ctx, scope, data, given.Has("force"), true, t.say)
		if err != nil {
			return "", err
		}
		if imported.Installed > 0 {
			t.add("\n%s", c.finish(ctx, call, given.Has("now")))
		}
		return t.String(), nil
	}
	return "", given.Wrong(usage)
}

func (c *commands) tap(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	action := "list"
	if len(given.Words) > 0 {
		action = strings.ToLower(given.Words[0])
	}
	switch action {
	case "list":
		taps, err := c.hub.Taps(scope)
		if err != nil {
			return "", err
		}
		if len(taps) == 0 {
			return "No skill taps are configured. Add one with `/skills tap add <owner/repo>`.", nil
		}
		var t transcript
		t.add("**%s:**", strs.Count(len(taps), "skill tap"))
		for _, tap := range taps {
			t.add("- `%s` %s", tap.Repo, cmp.Or(tap.Path, "skills/"))
		}
		return t.String(), nil
	case "add":
		if len(given.Words) < 2 || len(given.Words) > 3 {
			return "", given.Wrong("Use /skills tap add <owner/repo> [path].")
		}
		path := ""
		if len(given.Words) == 3 {
			path = given.Words[2]
		}
		changed, err := c.hub.Tap(ctx, scope, given.Words[1], path, false)
		if err != nil {
			return "", err
		}
		if !changed {
			return given.Words[1] + " is already a skill tap.", nil
		}
		return "Added the skill tap " + given.Words[1] + ". Its skills appear in /skills search and browse.", nil
	case "remove":
		if len(given.Words) != 2 {
			return "", given.Wrong("Use /skills tap remove <owner/repo>.")
		}
		changed, err := c.hub.Tap(ctx, scope, given.Words[1], "", true)
		if err != nil {
			return "", err
		}
		if !changed {
			return given.Words[1] + " is not a skill tap, so nothing changed.", nil
		}
		return "Removed the skill tap " + given.Words[1] + ".", nil
	}
	return "", given.Wrong("Use /skills tap list, /skills tap add <owner/repo> [path], or /skills tap remove <owner/repo>.")
}

// keptLines formats the built-in skills kept on opt-out with the reason for each.
func keptLines(t *transcript, kept []skills.Kept) {
	for _, k := range kept {
		t.add("- `%s` kept: %s", k.Name, strings.TrimSuffix(k.Reason, "."))
	}
}

func (c *commands) optOut(_ context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	var t transcript
	if given.Has("dry") {
		removed, kept, err := scope.RemovePristine(true)
		if err != nil {
			return "", err
		}
		if len(removed) == 0 {
			t.add("Opting out with --remove would not remove any built-in skills.")
		} else {
			t.add("Opting out with --remove would remove %s: %s.", strs.Count(len(removed), "unedited built-in skill"), strings.Join(removed, ", "))
		}
		keptLines(&t, kept)
		return t.String(), nil
	}
	message, _, err := scope.OptOut(true)
	if err != nil {
		return "", err
	}
	t.add("%s", message)
	if given.Has("remove") {
		removed, kept, err := scope.RemovePristine(false)
		if err != nil {
			return "", err
		}
		if len(removed) > 0 {
			t.add("Removed %s: %s.", strs.Count(len(removed), "unedited built-in skill"), strings.Join(removed, ", "))
		}
		keptLines(&t, kept)
	}
	return t.String(), nil
}

func (c *commands) optIn(ctx context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	message, _, err := scope.OptOut(false)
	if err != nil {
		return "", err
	}
	if !given.Has("sync") {
		return message, nil
	}
	result, err := scope.Sync(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s Copied %s and updated %s.", message, strs.Count(len(result.Copied), "built-in skill"),
		strs.Count(len(result.Updated), "built-in skill")), nil
}

func (c *commands) repair(_ context.Context, _ *slash.Call, scope *skills.Scope, given slash.Given) (string, error) {
	result, err := scope.Repair(given.Rest(0), given.Has("restore"))
	if err != nil {
		return "", err
	}
	var t transcript
	if len(result.Restored) > 0 {
		t.add("Restored the official copy of %s.", strings.Join(result.Restored, ", "))
	}
	if len(result.Backfilled) > 0 {
		t.add("Recorded %s as hub installs: %s.", strs.Count(len(result.Backfilled), "official skill"), strings.Join(result.Backfilled, ", "))
	}
	if len(result.BackedUp) > 0 {
		t.add("Moved %s aside to %s.", strs.Count(len(result.BackedUp), "conflicting copy"), result.BackupDir)
	}
	return cmp.Or(t.String(), "Every official skill in this profile is already recorded."), nil
}
