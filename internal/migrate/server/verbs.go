package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /migrate as a session or a chat app runs them, answered in text a user reads
type Verbs struct {
	migrate *migrate.Migrate
}

// Who runs words of /migrate
type From struct {
	// Typed at this computer, in a session of the terminal app: where a plan, which names the user's files, is shown, and where an import,
	// which reads them and writes keys, runs
	Here bool
}

// What a user types after the slash to reach the verbs
const Command = "migrate"

// What /migrate takes
const Usage = "[list] | plan|run <program> [--keys] [--overwrite|--rename] [--with|--without <part>...] [--preset <name>] [--into <profile>] " +
	"[--place <path>] [--part <name>...] | paste <program> [--run] <reply> | again [<program>] [--anyway] | undo <program> | " +
	"clean <program> [--dry] [--anyway] | prompt <program> | help"

// What /migrate help answers
const guide = "**/migrate** — import another agent app's settings, credentials, memory, skills and MCP servers.\n" +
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
	"     `--take <key>`, `--leave <key>`  Include or exclude an item by its plan key\n" +
	"     `--anyway`                  Continue while the source app is running\n" +
	"  `/migrate paste <program> <reply>`  Preview a pasted export; --run imports it\n" +
	"  `/migrate again [<program>]`   Import source changes since the last import; --anyway allows a running source app\n" +
	"  `/migrate undo <program>`      Undo the latest import\n" +
	"  `/migrate clean <program>`     Rename the source folder to prevent reuse without deleting it; --dry previews, --anyway allows a running source app\n" +
	"  `/migrate prompt <program>`    Show the prompt to request an export\n" +
	"\n" +
	"Programs: %s. Chat apps can only list imports. Run other commands in the terminal app on this computer."

// Options the verbs that read a setup take
var asking = slash.Options{Flags: "keys overwrite rename anyway run dry", Values: "preset into place", Lists: "with without part take leave"}

// Runs the words after /migrate on the profile of the settings. What they answered, or an error the user reads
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
	if verb != "list" && verb != "ls" && !from.Here {
		return "", errors.New("/migrate " + verb + " runs only in the icebath app at this computer, because it reads your files and writes keys. " +
			"Here, /migrate lists what was found and brought in.")
	}
	takes := asking
	if verb == "paste" {
		takes.Raw = 1
	}
	given, err := slash.Parse(Command, verb, Usage, takes, line, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "list", "ls":
		return v.list(ctx, cfg, from)
	case "plan", "show":
		ask, err := v.ask(given, "")
		if err != nil {
			return "", err
		}
		return v.plan(ctx, cfg, ask)
	case "run", "import", "bring":
		ask, err := v.ask(given, "")
		if err != nil {
			return "", err
		}
		return v.run(ctx, cfg, ask)
	case "paste":
		if len(given.Words) < 2 {
			return "", given.Wrong("Give the program, then paste its reply.")
		}
		ask, err := v.ask(given, given.Text(1))
		if err != nil {
			return "", err
		}
		if given.Has("run") {
			return v.run(ctx, cfg, ask)
		}
		return v.plan(ctx, cfg, ask)
	case "again", "sync":
		return v.again(ctx, cfg, given)
	case "undo", "back":
		name, err := given.One("Give the program to undo the newest import for.")
		if err != nil {
			return "", err
		}
		result, err := v.migrate.Undo(ctx, cfg, name, placed(cfg, given.Value("place")), "", nil)
		if err != nil {
			return "", err
		}
		return said("Took back the "+name+" import", result), nil
	case "clean":
		name, err := given.One("Give the program to rename the folder for.")
		if err != nil {
			return "", err
		}
		cleaned, err := v.migrate.Clean(ctx, cfg, name, placed(cfg, given.Value("place")), given.Has("dry"), given.Has("anyway"))
		if err != nil {
			return "", err
		}
		return cleanSaid(cleaned, given.Has("dry")), nil
	case "prompt":
		name, err := given.One("Give the program to show the export prompt for.")
		if err != nil {
			return "", err
		}
		source, ok := v.migrate.Source(name)
		switch {
		case !ok:
			return "", fmt.Errorf("icebath can't bring in a program named %s.", name)
		case source.Prompt == "":
			return "", fmt.Errorf("%s does not need an export. icebath reads its files directly.", source.Title)
		}
		return "Send " + source.Title + " this message, then paste its reply with /migrate paste " + source.Name + " or on the Migrate page:\n\n" +
			source.Prompt, nil
	}
	return "", slash.Wrong(Command, Usage, fmt.Sprintf("/migrate has no %s. /migrate help says what it takes.", strs.Typed(verb)))
}

// Words given to a verb, lower case
func lowered(given slash.Given) []string {
	var out []string
	for _, word := range given.Words {
		out = append(out, strings.ToLower(word))
	}
	return out
}

// Every program icebath brings in, by name
func (v *Verbs) names() []string {
	var out []string
	for _, source := range v.migrate.Sources() {
		out = append(out, source.Name)
	}
	return out
}

// A place given, as the profile's environment names it, empty for none
func placed(cfg *config.Config, path string) string {
	if path == "" {
		return ""
	}
	return fsx.ExpandFrom(path, cfg.Getenv)
}

// Reads the words of plan, run and paste as an ask: the program named first, its options after it
func (v *Verbs) ask(given slash.Given, text string) (migrate.Ask, error) {
	if len(given.Words) == 0 {
		return migrate.Ask{}, given.Wrong("Give the program: " + strs.Or(v.names()) + ".")
	}
	if text == "" && len(given.Words) > 1 {
		return migrate.Ask{}, given.Wrong("Give one program, followed by its options.")
	}
	ask := migrate.Ask{Source: strings.ToLower(given.Words[0]), Place: given.Value("place"), Text: text, With: given.All("with"),
		Without: given.All("without"), Preset: given.Value("preset"), Parts: given.All("part"), Keys: given.Has("keys"), Into: given.Value("into"),
		Anyway: given.Has("anyway")}
	switch {
	case given.Has("overwrite") && given.Has("rename"):
		return migrate.Ask{}, given.Wrong("Settle conflicts one way: --overwrite or --rename.")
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

// The programs found and the setups the profile brought in, each with how it stands against its source. At this computer with where each is
func (v *Verbs) list(ctx context.Context, cfg *config.Config, from From) (string, error) {
	found := v.migrate.Found(cfg)
	standings, err := v.migrate.Standings(ctx, cfg)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("**Other agents**\n")
	if len(found) == 0 {
		b.WriteString("  No other agent's setup was found on this computer.\n")
	}
	for _, f := range found {
		for _, spot := range f.Places {
			line := "  " + f.Source.Title
			if from.Here {
				line += " — " + migrate.Where(spot.Place)
			}
			if spot.Last.ID == "" {
				line += ": not brought in"
			} else {
				line += ": brought in " + spot.Last.At.Local().Format("2006-01-02 15:04")
				if spot.Last.State == migrate.Running {
					line += ", cut short"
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
		b.WriteString("\n/migrate plan <program> shows what would come in; /migrate again brings in what changed.")
	}
	return strings.TrimSpace(b.String()), nil
}

// What changed at a source since it was brought in, a phrase
func moved(s migrate.Standing) string {
	var parts []string
	if s.Changed > 0 {
		parts = append(parts, strs.Count(s.Changed, "thing")+" changed")
	}
	if s.Fresh > 0 {
		parts = append(parts, strs.Number(float64(s.Fresh))+" new")
	}
	if s.Edited > 0 {
		parts = append(parts, strs.Number(float64(s.Edited))+" changed here too")
	}
	return strings.Join(parts, ", ") + " since"
}

// Marks of the states of items in a plan of text
func mark(item migrate.Item) string {
	switch {
	case item.Fit.State == migrate.Refused:
		return "✗"
	case item.Again == migrate.Unchanged || item.Fit.State == migrate.Same:
		return "="
	case item.Comes():
		return "+"
	case item.Fit.State == migrate.Differs || item.Again == migrate.Edited:
		return "⚠"
	}
	return "·"
}

// Writes out the plan of the ask as text a user reads
func (v *Verbs) plan(ctx context.Context, cfg *config.Config, ask migrate.Ask) (string, error) {
	plan, err := v.migrate.Plan(ctx, cfg, ask)
	if err != nil {
		return "", err
	}
	return Described(plan, true), nil
}

// A plan as text: what comes and from where, by kind, then what to know. With hints, the words that change it
func Described(plan migrate.Plan, hints bool) string {
	var b strings.Builder
	into := plan.Profile
	if plan.Made {
		into += ", a profile made for it"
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
	parts := []string{strs.Count(comes, "thing") + " to bring in"}
	if same > 0 {
		parts = append(parts, strs.Number(float64(same))+" held already")
	}
	if conflicts > 0 {
		parts = append(parts, strs.Count(conflicts, "conflict"))
	}
	if refused > 0 {
		parts = append(parts, strs.Number(float64(refused))+" that can't come")
	}
	b.WriteString(strings.Join(parts, ", ") + ".\n")
	if len(plan.Running) > 0 {
		b.WriteString("⚠ " + plan.Source.Title + " is running: " + strings.Join(plan.Running, "; ") + ". Stop it before bringing it in.\n")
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
			line += " — " + shown
		}
		switch {
		case item.Fit.State == migrate.Refused:
			line += ". Can't come: " + item.Fit.Why
		case item.Again == migrate.Unchanged:
			line += ". Brought in before, unchanged since"
		case item.Fit.State == migrate.Same:
			line += ". Held already"
		case item.Again == migrate.Edited:
			line += ". Changed locally since the import, so the local version stays"
		case item.Fit.State == migrate.Differs && !item.Comes():
			line += ". Differs from this profile's value (" + item.Fit.Held + "), which stays"
		case item.Comes():
			line += ". " + strs.Filled(item.Fit.Does, "Comes in")
			if item.Fit.State == migrate.Differs {
				line += ", over " + item.Fit.Held
			}
		case item.Fit.Ask != "" && !item.Take:
			line += ". " + strings.TrimSuffix(item.Fit.Ask, ".") + ". Import it with --take " + item.Thing.Key
		case item.Thing.Secret && !item.Take:
			line += ". A key, left unless keys come"
			keys = true
		default:
			line += ". Left"
		}
		b.WriteString(line + "\n")
		where := "      `" + item.Thing.Key + "`"
		if item.Thing.From != "" {
			where += ", from " + item.Thing.From
		}
		b.WriteString(where + "\n")
	}
	if len(plan.Notes) > 0 {
		b.WriteString("\n**To know**\n")
		for _, note := range plan.Notes {
			b.WriteString("  " + note + "\n")
		}
	}
	if len(plan.Left) > 0 {
		b.WriteString("\n**No place in icebath**\n")
		for _, left := range plan.Left {
			b.WriteString("  " + left + "\n")
		}
	}
	if hints {
		b.WriteString("\nBring it in with /migrate run " + plan.Source.Name)
		if keys {
			b.WriteString(" (add --keys to bring its keys)")
		}
		if conflicts > 0 {
			b.WriteString("; --overwrite replaces what differs")
		}
		b.WriteString(".")
	}
	return strings.TrimSpace(b.String())
}

// Brings in what the ask takes and says what came of it
func (v *Verbs) run(ctx context.Context, cfg *config.Config, ask migrate.Ask) (string, error) {
	result, err := v.migrate.Apply(ctx, cfg, ask, "", nil)
	if err != nil {
		return "", err
	}
	if len(result.Outcomes) == 0 {
		return "Nothing can be imported, so nothing changed. /migrate plan " + ask.Source + " explains why.", nil
	}
	return said("Brought in "+ask.Source, result), nil
}

// Brings in again what changed at the sources the words name, every source the profile brought in when they name none
func (v *Verbs) again(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	record, err := migrate.Read(cfg)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, imp := range record.Places() {
		if imp.State == migrate.Undone || len(given.Words) > 0 && !slices.Contains(lowered(given), imp.Source) {
			continue
		}
		result, err := v.migrate.Again(ctx, cfg, imp.Source, imp.Place, given.Has("anyway"), nil)
		switch {
		case err != nil:
			lines = append(lines, imp.Title+": "+strs.Sentence(err.Error()))
		case len(result.Outcomes) == 0:
			lines = append(lines, imp.Title+": nothing changed since it was brought in.")
		default:
			lines = append(lines, said(imp.Title+" again", result))
		}
	}
	if len(lines) == 0 {
		return "This profile brought nothing in to bring in again. /migrate lists what was found.", nil
	}
	return strings.Join(lines, "\n\n"), nil
}

// said returns an import's or an undo's outcome as text: a line for the successes, each failure, and the account's location.
func said(head string, result migrate.Result) string {
	var b strings.Builder
	done := len(result.Outcomes) - result.Failed
	fmt.Fprintf(&b, "%s: %s done", head, strs.Count(done, "thing"))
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
		b.WriteString("A snapshot was taken first: " + result.Snapshot + ".\n")
	}
	if result.Folder != "" && fsx.Exists(result.Folder) {
		b.WriteString("The account and what was kept for you are in " + filepath.Clean(result.Folder) + ".\n")
	}
	return strings.TrimSpace(b.String())
}

// cleanSaid returns what a cleanup did or would do, as text.
func cleanSaid(cleaned migrate.Cleaned, dry bool) string {
	var b strings.Builder
	if dry {
		b.WriteString("The folder would be renamed to " + filepath.Clean(cleaned.To) + ", nothing in it removed.\n")
	} else {
		b.WriteString("The folder was renamed to " + filepath.Clean(cleaned.To) + ". Rename it back to use the program again.\n")
	}
	for _, held := range cleaned.Held {
		b.WriteString("  " + held + "\n")
	}
	return strings.TrimSpace(b.String())
}
