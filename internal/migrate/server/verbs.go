package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs executes /migrate slash commands and formats responses for display.
type Verbs struct {
	migrate *migrate.Migrate
}

// From describes the caller context for a /migrate command.
type From struct {
	// Own is set for one of icebath's own clients, which may write settings and keys into a profile it reaches:
	// import a pasted export, show the export prompt, or undo an import.
	Own bool
	// Here is set for one of those on the computer that runs icebath, connected for the whole settings folder (server.Here), which may
	// also read another app's files on that computer.
	Here bool
}

// Reads reports whether ask reads the computer that runs icebath: every import but a reply pasted for a program that takes one, with no
// folder of that computer named in its fields. An unknown program reads nothing, and planning it reports it unknown.
func Reads(mg *migrate.Migrate, ask migrate.Ask) bool {
	source, ok := mg.Source(strings.ToLower(strings.TrimSpace(ask.Source)))
	if !ok {
		return false
	}
	if !source.Pasted || strings.TrimSpace(ask.Text) == "" {
		return true
	}
	return slices.ContainsFunc(source.Fields, func(field migrate.Field) bool {
		return field.Folder && strings.TrimSpace(ask.Values[field.Name]) != ""
	})
}

// reached refuses an import into a profile the caller's connection does not reach (server.Reaches). The profile an import goes into
// is named outside the request's profile field, which the server confines on its own.
func reached(ctx context.Context, into string) error {
	into = strings.ToLower(strings.TrimSpace(into))
	if into == "" || server.Reaches(ctx, into) {
		return nil
	}
	return errors.New("This connection's ticket does not reach the profile " + into + ", so nothing was imported into it.")
}

// pastes returns the programs that take a pasted export, which a client elsewhere imports with /migrate paste.
func (v *Verbs) pastes() []string {
	var out []string
	for _, source := range v.migrate.Sources() {
		if source.Pasted {
			out = append(out, source.Name)
		}
	}
	return out
}

// Command is the slash command name.
const Command = "migrate"

// Usage is the slash command synopsis.
const Usage = "[list] | plan|run <program> [--keys] [--overwrite|--rename] [--with|--without <part>...] [--preset <name>] [--into <profile>] " +
	"[--place <path>] [--part <name>...] [--take|--leave <key>...] [--settle <key>=<way>...] | paste <program> [--run] <reply> | " +
	"again [<program>] [--anyway] | undo <program> | clean <program> [--dry] [--anyway] | prompt <program> | help"

// Help text for /migrate.
const guide = "**/migrate**: import another agent app's settings, credentials, memory, skills, and MCP servers.\n" +
	"\n" +
	"  `/migrate`                     List detected apps and previous imports\n" +
	"  `/migrate plan <program>`      Preview sources, destinations and conflicts\n" +
	"  `/migrate run <program>`       Import after taking a snapshot of every profile\n" +
	"     `--keys`                    Include keys, tokens and passwords in the profile's .env\n" +
	"     `--overwrite`, `--rename`   Resolve conflicts by overwriting or renaming (default: keep existing values)\n" +
	"     `--with <part>`, `--without <part>`  Include or exclude a category, such as --without sessions\n" +
	"     `--preset <name>`           Use a category preset, such as OpenClaw's user-data\n" +
	"     `--into <profile>`          Import into a separate profile\n" +
	"     `--place <path>`            Read from a custom source path\n" +
	"     `--part <name>`             Select part of a multi-part export, such as one Grok Bot\n" +
	"     `--take <key>`, `--leave <key>`  Include or exclude an item by its plan key. A conflicting item taken without --overwrite or " +
	"--rename takes the first resolution it offers, and a secret needs --keys\n" +
	"     `--settle <key>=<way>`      Resolve one item's conflict by keep or a way the plan offers for it, such as replace\n" +
	"     `--anyway`                  Continue while the source app is running\n" +
	"  `/migrate paste <program> <reply>`  Preview a pasted export; --run imports it\n" +
	"  `/migrate again [<program>]`   Import source changes since the last import; --anyway allows a running source app\n" +
	"  `/migrate undo <program>`      Undo the latest import\n" +
	"  `/migrate clean <program>`     Rename the source folder to prevent reuse without deleting it; --dry previews, --anyway allows a running source app\n" +
	"  `/migrate prompt <program>`    Show the prompt to request an export\n" +
	"\n" +
	"Programs: %s. Chat apps can only list imports. Plan, run, again and clean read the other app's files, so they run in an icebath " +
	"client on the computer that runs icebath; paste, prompt and undo run in any icebath client."

// Option definitions for /migrate subcommands.
var asking = slash.Options{Flags: "keys overwrite rename anyway run dry", Values: "preset into place",
	Lists: "with without part take leave settle"}

// Run parses and executes a /migrate subcommand against cfg.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, from From, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	if slash.Helping(verb) {
		return fmt.Sprintf(guide, strings.Join(v.names(), ", ")), nil
	}
	switch verb {
	case "list", "ls":
	case "plan", "show", "run", "import", "bring", "again", "sync", "clean":
		if !from.Here {
			refusal := "/migrate " + verb + " reads another app's files on the computer that runs icebath, so it is only available in an " +
				"icebath client on that computer, connected for the whole settings folder."
			if !from.Own {
				refusal += " Here, /migrate lists detected and imported setups."
			} else if pastes := v.pastes(); len(pastes) > 0 {
				refusal += " Here, /migrate paste imports an export you paste from " + strs.Or(pastes) + "."
			}
			return "", errors.New(refusal)
		}
	default:
		if !from.Own {
			return "", errors.New("/migrate " + verb + " is only available in an icebath client, because it writes " +
				"settings and keys into the profile. Here, /migrate lists detected and imported setups.")
		}
	}
	takes := asking
	running := false
	if verb == "paste" {
		takes.Raw = 1
		// The usage puts --run between the program and the reply, where the reply's raw text would otherwise swallow it.
		if len(words) > 1 && strings.EqualFold(words[1].Text, "--run") {
			running, words = true, append(words[:1:1], words[2:]...)
		}
	}
	given, err := slash.Parse(Command, verb, Usage, takes, line, words)
	if err != nil {
		return "", err
	}
	running = running || given.Has("run")
	// Importing adds tool servers, scheduled jobs, hooks and keys to the profile, and undoing puts back the settings an import replaced,
	// so a sender who may not lower a protection (tools.GuardOf) cannot do either, as MigrateService keeps both to CanLower.
	switch verb {
	case "run", "import", "bring", "again", "sync", "undo", "back", "paste":
		if why := tools.GuardOf(ctx); why != "" && (verb != "paste" || running) {
			return "", errors.New("/migrate " + verb + " adds or puts back tool servers, scheduled jobs, hooks and keys in the profile, so it " +
				"was not run. " + why)
		}
	}
	switch verb {
	case "list", "ls":
		return v.list(ctx, cfg, from)
	case "plan", "show":
		ask, err := v.ask(ctx, from, given, "")
		if err == nil {
			err = v.settles(ctx, cfg, &ask, given)
		}
		if err != nil {
			return "", err
		}
		return v.plan(ctx, cfg, ask)
	case "run", "import", "bring":
		ask, err := v.ask(ctx, from, given, "")
		if err == nil {
			err = v.settles(ctx, cfg, &ask, given)
		}
		if err != nil {
			return "", err
		}
		return v.run(ctx, cfg, ask)
	case "paste":
		if len(given.Words) < 2 {
			return "", given.Wrong("Specify the program, followed by its pasted export.")
		}
		ask, err := v.ask(ctx, from, given, given.Text(1))
		if err == nil {
			err = v.settles(ctx, cfg, &ask, given)
		}
		if err != nil {
			return "", err
		}
		// A client elsewhere imports only what it pastes, never a file of the computer that runs icebath.
		if !from.Here && Reads(v.migrate, ask) {
			return "", fmt.Errorf("%s does not take a pasted export, so it can only be imported from its files in an icebath client on the "+
				"computer that runs icebath.", ask.Source)
		}
		if running {
			return v.run(ctx, cfg, ask)
		}
		return v.plan(ctx, cfg, ask)
	case "again", "sync":
		return v.again(ctx, cfg, given)
	case "undo", "back":
		name, err := given.One("Specify the program to undo the latest import for.")
		if err != nil {
			return "", err
		}
		name = strings.ToLower(strings.TrimSpace(name))
		// Without --place the program's latest import is undone wherever it came from, a folder of the other app or a pasted export, as
		// the help, the import report and the security check's advice say; with it, the latest import from that place.
		id := ""
		if given.Value("place") == "" {
			id = newest(cfg, name)
		}
		result, err := v.migrate.Undo(ctx, cfg, name, placed(cfg, given.Value("place")), id, nil)
		if err != nil {
			return "", err
		}
		return said("Undid "+name+" import", result), nil
	case "clean":
		name, err := given.One("Specify the program whose directory should be renamed.")
		if err != nil {
			return "", err
		}
		cleaned, err := v.migrate.Clean(ctx, cfg, name, placed(cfg, given.Value("place")), given.Has("dry"), given.Has("anyway"))
		if err != nil {
			return "", err
		}
		return cleanSaid(cleaned, given.Has("dry")), nil
	case "prompt":
		name, err := given.One("Specify the program to show the export prompt for.")
		if err != nil {
			return "", err
		}
		source, ok := v.migrate.Source(name)
		switch {
		case !ok:
			return "", fmt.Errorf("Unknown program %s.", name)
		case source.Prompt == "":
			return "", fmt.Errorf("%s does not require an export; icebath reads its files directly.", source.Title)
		}
		return "Send " + source.Title + " this prompt, then paste the reply with /migrate paste " + source.Name + ":\n\n" +
			source.Prompt, nil
	}
	return "", slash.Wrong(Command, Usage, fmt.Sprintf("/migrate has no subcommand %s. Run /migrate help for usage.", strs.Typed(verb)))
}

// Returns positional arguments lowercased.
func lowered(given slash.Given) []string {
	var out []string
	for _, word := range given.Words {
		out = append(out, strings.ToLower(word))
	}
	return out
}

// Returns registered source names.
func (v *Verbs) names() []string {
	var out []string
	for _, source := range v.migrate.Sources() {
		out = append(out, source.Name)
	}
	return out
}

// newest returns the ID of source's latest import into cfg's profile that is not undone, from whatever place, or "" when there is none
// or the record cannot be read, which Undo then reports. Undo checks the import again under the record's lock, so one undone meanwhile
// is reported as undone and nothing else is undone in its place.
func newest(cfg *config.Config, source string) string {
	// A record that cannot be read is read as one with no imports (migrate.Read), and Undo, reading it again, reports why.
	record, _ := migrate.Read(cfg)
	for i := len(record.Imports) - 1; i >= 0; i-- {
		if imp := record.Imports[i]; imp.Source == source && imp.State != migrate.Undone {
			return imp.ID
		}
	}
	return ""
}

// Expands a user-supplied source path against cfg's environment.
func placed(cfg *config.Config, path string) string {
	if path == "" {
		return ""
	}
	return fsx.ExpandFrom(path, cfg.Getenv)
}

// Builds a migrate.Ask from parsed slash command arguments, refusing a profile to import into that the caller's connection does not
// reach, and marking it Elsewhere for a caller that may not read the computer that runs icebath.
func (v *Verbs) ask(ctx context.Context, from From, given slash.Given, text string) (migrate.Ask, error) {
	if len(given.Words) == 0 {
		return migrate.Ask{}, given.Wrong("Specify a program: " + strs.Or(v.names()) + ".")
	}
	if text == "" && len(given.Words) > 1 {
		return migrate.Ask{}, given.Wrong("Specify one program followed by its options.")
	}
	if err := reached(ctx, given.Value("into")); err != nil {
		return migrate.Ask{}, err
	}
	ask := migrate.Ask{Source: strings.ToLower(given.Words[0]), Place: given.Value("place"), Text: text, With: given.All("with"),
		Without: given.All("without"), Preset: given.Value("preset"), Parts: given.All("part"), Keys: given.Has("keys"), Into: given.Value("into"),
		Anyway: given.Has("anyway"), Elsewhere: !from.Here}
	switch {
	case given.Has("overwrite") && given.Has("rename"):
		return migrate.Ask{}, given.Wrong("Choose one conflict resolution: --overwrite or --rename.")
	case given.Has("overwrite"):
		ask.Settle = migrate.Replace
	case given.Has("rename"):
		ask.Settle = migrate.Rename
	}
	if takes, leaves := given.All("take"), given.All("leave"); len(takes)+len(leaves) > 0 {
		ask.Choices = map[string]migrate.Choice{}
		for _, key := range takes {
			ask.Choices[key] = migrate.Choice{Take: true, Settle: ask.Settle}
		}
		for _, key := range leaves {
			ask.Choices[key] = migrate.Choice{}
		}
	}
	return ask, nil
}

// settles applies each --settle <key>=<way> of given to ask by the rule MigrateService.Edit settles an item by, refusing a key the plan
// does not have and a way the item does not offer.
func (v *Verbs) settles(ctx context.Context, cfg *config.Config, ask *migrate.Ask, given slash.Given) error {
	asked := given.All("settle")
	if len(asked) == 0 {
		return nil
	}
	plan, err := v.migrate.Plan(ctx, cfg, *ask)
	if err != nil {
		return err
	}
	for _, each := range asked {
		key, way, ok := strings.Cut(each, "=")
		key, way = strings.TrimSpace(key), strings.ToLower(strings.TrimSpace(way))
		if !ok || key == "" || way == "" {
			return given.Wrong("Give --settle as <key>=<way>, such as --settle setting/model=replace.")
		}
		if _, err := ask.Edit(plan, migrate.EditSettle, key, "", migrate.Settle(way)); err != nil {
			return err
		}
	}
	return nil
}

// Formats detected sources and existing imports with their upstream status.
func (v *Verbs) list(ctx context.Context, cfg *config.Config, from From) (string, error) {
	found := v.migrate.Found(cfg)
	standings, err := v.migrate.Standings(ctx, cfg)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("**Other agents**\n")
	if len(found) == 0 {
		b.WriteString("  No other agent configurations found locally.\n")
	}
	for _, f := range found {
		for _, spot := range f.Places {
			line := "  " + f.Source.Title
			if from.Here {
				line += ": " + migrate.Where(spot.Place)
			}
			if spot.Last.ID == "" {
				line += ": not imported"
			} else {
				line += ": imported " + spot.Last.At.Local().Format("2006-01-02 15:04")
				if spot.Last.State == migrate.Running {
					line += ", interrupted"
				}
				for _, standing := range standings {
					if standing.Import.ID == spot.Last.ID && standing.Moved() {
						line += ", " + moved(standing)
					}
				}
			}
			b.WriteString(line + "\n")
		}
	}
	if from.Here && len(found) > 0 {
		b.WriteString("\nRun /migrate plan <program> to preview, or /migrate again to sync upstream changes.")
	}
	return strings.TrimSpace(b.String()), nil
}

// Formats upstream and local change counts for a Standing.
func moved(s migrate.Standing) string {
	var parts []string
	if s.Changed > 0 {
		parts = append(parts, strs.Count(s.Changed, "item")+" updated")
	}
	if s.Fresh > 0 {
		parts = append(parts, strs.Number(float64(s.Fresh))+" new")
	}
	if s.Edited > 0 {
		parts = append(parts, strs.Number(float64(s.Edited))+" modified in both")
	}
	return strings.Join(parts, ", ") + " since import"
}

// Returns a single-character status marker for a plan item.
func mark(item migrate.Item) string {
	switch {
	case item.Fit.State == migrate.Refused:
		return "✗"
	// An item taken again, unchanged since an earlier import, still comes.
	case item.Comes():
		return "+"
	case item.Again == migrate.Unchanged || item.Fit.State == migrate.Same:
		return "="
	case item.Fit.State == migrate.Differs || item.Again == migrate.Edited:
		return "⚠"
	}
	return "·"
}

// Computes and formats the import plan for ask.
func (v *Verbs) plan(ctx context.Context, cfg *config.Config, ask migrate.Ask) (string, error) {
	plan, err := v.migrate.Plan(ctx, cfg, ask)
	if err != nil {
		return "", err
	}
	return Described(plan, true), nil
}

// Described formats an import plan as Markdown text, optionally ending with the /migrate command that imports it.
func Described(plan migrate.Plan, hints bool) string {
	var b strings.Builder
	into := plan.Profile
	if plan.Made {
		into += ", a new profile"
	}
	fmt.Fprintf(&b, "**%s** from %s into %s\n", plan.Source.Title, migrate.Where(plan.Place), into)
	comes, same, conflicts, refused := 0, 0, 0, 0
	for _, item := range plan.Items {
		switch {
		case item.Comes():
			comes++
		case item.Fit.State == migrate.Refused:
			refused++
		case item.Fit.State == migrate.Differs || item.Again == migrate.Edited:
			conflicts++
		case item.Fit.State == migrate.Same || item.Again == migrate.Unchanged:
			same++
		}
	}
	parts := []string{strs.Count(comes, "item") + " to import"}
	if same > 0 {
		parts = append(parts, strs.Number(float64(same))+" already present")
	}
	if conflicts > 0 {
		parts = append(parts, strs.Count(conflicts, "conflict"))
	}
	if refused > 0 {
		parts = append(parts, strs.Number(float64(refused))+" blocked")
	}
	b.WriteString(strings.Join(parts, ", ") + ".\n")
	if len(plan.Running) > 0 {
		b.WriteString("⚠ " + plan.Source.Title + " is running: " + strings.Join(plan.Running, "; ") + ". Stop it before importing.\n")
	}
	kind := migrate.Kind("")
	keys := false
	for _, item := range plan.Items {
		if item.Thing.Kind() != kind {
			kind = item.Thing.Kind()
			fmt.Fprintf(&b, "\n**%s**\n", kind.Title())
		}
		line := "  " + mark(item) + " " + item.Thing.Title
		if shown := item.Thing.Shown(); shown != "" && shown != item.Thing.Title {
			line += ": " + shown
		}
		switch {
		case item.Fit.State == migrate.Refused:
			line += ". Blocked: " + item.Fit.Why
		// What an item taken by a choice does comes before what it was, so an item unchanged or edited since an earlier import and
		// taken again says it is imported.
		case item.Comes():
			line += ". " + strs.Filled(item.Fit.Does, "Will import")
			if item.Fit.State == migrate.Differs {
				line += ", overwriting " + item.Fit.Held
			}
		case item.Again == migrate.Unchanged:
			line += ". Previously imported, unchanged since"
		case item.Fit.State == migrate.Same:
			line += ". Already present"
		case item.Again == migrate.Edited:
			line += ". Modified locally since import, so the local version is kept"
		case item.Fit.State == migrate.Differs:
			line += ". Conflicts with the current profile value (" + item.Fit.Held + "), so the local value is kept"
		case item.Fit.Ask != "" && !item.Take:
			line += ". " + strings.TrimSuffix(item.Fit.Ask, ".") + ". Import with --take " + item.Thing.Key
		case item.Thing.Secret && !item.Take:
			line += ". Secret, skipped unless --keys is set"
			keys = true
		default:
			line += ". Skipped"
		}
		b.WriteString(line + "\n")
		where := "      `" + item.Thing.Key + "`"
		if item.Thing.From != "" {
			where += ", from " + item.Thing.From
		}
		b.WriteString(where + "\n")
	}
	if len(plan.Notes) > 0 {
		b.WriteString("\n**Notes**\n")
		for _, note := range plan.Notes {
			b.WriteString("  " + note + "\n")
		}
	}
	if len(plan.Left) > 0 {
		b.WriteString("\n**Not supported in icebath**\n")
		for _, left := range plan.Left {
			b.WriteString("  " + left + "\n")
		}
	}
	if hints {
		b.WriteString("\nRun /migrate run " + plan.Source.Name)
		if keys {
			b.WriteString(" (add --keys to include secrets)")
		}
		if conflicts > 0 {
			b.WriteString("; --overwrite replaces conflicting values")
		}
		b.WriteString(".")
	}
	return strings.TrimSpace(b.String())
}

// Executes the import for ask and formats the result.
func (v *Verbs) run(ctx context.Context, cfg *config.Config, ask migrate.Ask) (string, error) {
	result, err := v.migrate.Apply(ctx, cfg, ask, "", nil)
	if err != nil {
		return "", err
	}
	if len(result.Outcomes) == 0 {
		return "Nothing to import; no changes made. Run /migrate plan " + ask.Source + " for details.", nil
	}
	return said("Imported "+ask.Source, result), nil
}

// Re-imports upstream changes for the named sources, or all imported sources if none are specified.
func (v *Verbs) again(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	record, err := migrate.Read(cfg)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, imp := range record.Places() {
		// A place stands while any import from it is not undone, even when its newest one is.
		if _, ok := record.Last(imp.Source, imp.Place); !ok || len(given.Words) > 0 && !slices.Contains(lowered(given), imp.Source) {
			continue
		}
		result, err := v.migrate.Again(ctx, cfg, imp.Source, imp.Place, given.Has("anyway"), nil)
		switch {
		case err != nil:
			lines = append(lines, imp.Title+": "+strs.Sentence(err.Error()))
		case len(result.Outcomes) == 0:
			lines = append(lines, imp.Title+": unchanged since last import.")
		default:
			lines = append(lines, said(imp.Title+" re-import", result))
		}
	}
	if len(lines) == 0 {
		return "No previous imports found to update. Run /migrate to list detected sources.", nil
	}
	return strings.Join(lines, "\n\n"), nil
}

// said formats the result of an import or undo operation.
func said(head string, result migrate.Result) string {
	var b strings.Builder
	done := len(result.Outcomes) - result.Failed
	fmt.Fprintf(&b, "%s: %s succeeded", head, strs.Count(done, "item"))
	if result.Failed > 0 {
		fmt.Fprintf(&b, ", %d failed", result.Failed)
	}
	b.WriteString(".\n")
	for _, outcome := range result.Outcomes {
		m := "✓"
		if outcome.Failed {
			m = "✗"
		}
		b.WriteString("  " + m + " " + outcome.Title + ": " + outcome.Said + "\n")
	}
	if result.Snapshot != "" {
		b.WriteString("Pre-import snapshot: " + result.Snapshot + ".\n")
	}
	if result.Folder != "" && fsx.Exists(result.Folder) {
		b.WriteString("Import report and saved files are in " + filepath.Clean(result.Folder) + ".\n")
	}
	return strings.TrimSpace(b.String())
}

// cleanSaid formats the result or dry-run preview of a directory rename.
func cleanSaid(cleaned migrate.Cleaned, dry bool) string {
	var b strings.Builder
	if dry {
		b.WriteString("Would rename directory to " + filepath.Clean(cleaned.To) + " without deleting any files.\n")
	} else {
		b.WriteString("Renamed directory to " + filepath.Clean(cleaned.To) + ". Rename it back to resume using the application.\n")
	}
	for _, held := range cleaned.Held {
		b.WriteString("  " + held + "\n")
	}
	return strings.TrimSpace(b.String())
}
