// Package slash implements /programs: every operation PackageService runs, as text, for a client that shows no programs of its own.
package slash

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesserver "github.com/lotekrelay/icebath/v2/internal/packages/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is the /programs argument syntax summary.
const usage = "[@profile] [list | show <program> | install [<program>...] [without <program>...] [for <target>] [trusted] | " +
	"remove <program>... | check [<program>...] | updates [<program>...] | update [<program>...] | pin <program> [<version>] | " +
	"reset <program> | clean | history | log [<path>] | env [<program>...] | verify [repair] | resolve <command> [<program>] | " +
	"environment <name> [<set or requirement>...] [project <folder> [extras <extra>...] [groups <group>...]]]"

// guide is the /programs help text.
const guide = "/programs lists the programs icebath installs and runs on its computer, by feature, and /programs show <program> says " +
	"where one stands and what you can do to it.\n" +
	"/programs install installs the required programs and the defaults this profile did not remove, or the programs you name. " +
	"without <program> leaves a default out of this and later installs, for <target> stages the programs for another system, and " +
	"trusted skips hashing the files of installed programs again.\n" +
	"/programs remove <program> stops using programs in this profile, deleting them when no other profile uses them. " +
	"/programs check checks installed programs and reinstalls the broken ones.\n" +
	"/programs updates asks which programs have newer versions, /programs update pins the newer versions and installs them for the " +
	"installed programs and the programs you name, /programs pin <program> <version> pins a version and /programs reset <program> goes " +
	"back to the build's pin, for every profile on this computer. " +
	"/programs clean deletes unused downloads.\n" +
	"/programs history lists the runs, /programs log shows the output of the last failed step, /programs env shows the environment " +
	"variables the programs need, /programs verify checks the installed files against their recorded digests, /programs resolve " +
	"<command> says where a command is found, and /programs environment <name> prepares a Python environment.\n" +
	"Installing, removing, checking, updating, pinning, resetting, cleaning and preparing environments run only from your icebath " +
	"client, and so do /programs log, env, verify and resolve, which show the server's files and folders."

// logLines caps how many lines of a log /programs log shows.
const logLines = 200

type commands struct {
	config *config.Config
	verbs  *packagesserver.Verbs
}

// Register adds /programs to registry, over the programs p manages for the profiles cfg serves.
func Register(registry *slash.Registry, cfg *config.Config, p *packages.Packages) {
	registry.Register(commands{config: cfg, verbs: packagesserver.NewVerbs(cfg, p)})
}

// Commands returns /programs.
func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "programs", Usage: usage, Help: "Install, repair, update and remove managed programs", LocalOnly: true,
		Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("programs"), Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	if cfg == nil {
		cfg = c.config
	}
	named, argument := profile.Split(call.Argument)
	if named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg = reached
	}
	words, err := strs.Chat(argument)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	if slash.Helping(verb) || slash.Asked(words, 0) {
		return "Usage: /programs " + usage + "\n" + guide, nil
	}
	given, err := slash.Parse("programs", verb, usage, slash.Options{}, argument, words)
	if err != nil {
		return "", err
	}
	rest := given.Words
	switch verb {
	case "list", "ls":
		if len(rest) > 0 {
			return "", given.Wrong("/programs list takes nothing after it. /programs show <program> describes one.")
		}
		call.Open(slash.OpenView("programs").WithArgument(strings.TrimSpace(call.Argument)))
		return c.list(cfg)
	case "show":
		name, err := given.One("Name the program to show.")
		if err != nil {
			return "", err
		}
		call.Open(slash.OpenView("programs").WithArgument(strings.TrimSpace(call.Argument)))
		return c.show(cfg, name)
	case "install":
		args, err := installing(given)
		if err != nil {
			return "", err
		}
		return c.job(ctx, call, "/programs install", false, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Install(ctx, cfg, args, r)
		})
	case "remove", "uninstall":
		if len(rest) == 0 {
			return "", given.Wrong("Name the programs to remove.")
		}
		return c.job(ctx, call, "/programs remove", false, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Remove(ctx, cfg, rest, r)
		})
	case "check", "repair":
		return c.job(ctx, call, "/programs check", false, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Check(ctx, cfg, rest, r)
		})
	case "updates":
		return c.updates(ctx, cfg, rest)
	case "update", "upgrade":
		return c.job(ctx, call, "/programs update", true, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Update(ctx, cfg, rest, r)
		})
	case "pin":
		if len(rest) == 0 || len(rest) > 2 {
			return "", given.Wrong("Name the program, then the version to pin. /programs reset <program> goes back to the build's pin.")
		}
		version := ""
		if len(rest) == 2 {
			version = rest[1]
		}
		return c.job(ctx, call, "/programs pin", true, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Pin(ctx, cfg, rest[0], version, r)
		})
	case "reset":
		name, err := given.One("Name the program to reset to the build's pin.")
		if err != nil {
			return "", err
		}
		return c.job(ctx, call, "/programs reset", true, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Pin(ctx, cfg, name, "", r)
		})
	case "clean":
		if len(rest) > 0 {
			return "", given.Wrong("/programs clean takes nothing after it.")
		}
		return c.job(ctx, call, "/programs clean", true, func(r packages.Reporter) (bool, error) {
			return c.verbs.Packages().Clean(ctx, cfg, r)
		})
	case "history", "runs":
		if len(rest) > 0 {
			return "", given.Wrong("/programs history takes nothing after it.")
		}
		return history(c.verbs.Packages().History(cfg)), nil
	case "log":
		if err := own(ctx, call, "/programs log", "shows files of the server's computer"); err != nil {
			return "", err
		}
		return c.log(cfg, rest)
	case "env", "variables":
		if err := own(ctx, call, "/programs env", "shows the folders of the server's computer"); err != nil {
			return "", err
		}
		return env(c.verbs.Packages().Env(rest)), nil
	case "verify":
		return c.verify(ctx, call, cfg, given)
	case "resolve", "which":
		if err := own(ctx, call, "/programs resolve", "shows the folders of the server's computer"); err != nil {
			return "", err
		}
		return c.resolve(cfg, given)
	case "environment":
		options, err := environment(given)
		if err != nil {
			return "", err
		}
		var python string
		said, err := c.job(ctx, call, "/programs environment", false, func(r packages.Reporter) (bool, error) {
			options.Report = r
			found, err := c.verbs.Packages().Environment(ctx, cfg, options)
			python = found
			return err == nil, err
		})
		if err != nil || python == "" {
			return said, err
		}
		return said + "\nPython environment " + options.Name + " is ready at " + python + ".", nil
	}
	if len(rest) == 0 {
		if _, err := c.verbs.Program(cfg, verb); err == nil {
			call.Open(slash.OpenView("programs").WithArgument(strings.TrimSpace(call.Argument)))
			return c.show(cfg, verb)
		}
	}
	return "", given.Wrong("/programs has no verb called " + strs.Typed(verb) + ". " + guide)
}

// own refuses what, which does what changes says, outside icebath's own clients: a sender whose chat app limits their commands, and a
// run a chat sender started (tools.AuthorOf).
func own(ctx context.Context, call *slash.Call, what, does string) error {
	if call.Commands != nil || !surface.IsLocal(call.Platform) || tools.AuthorOf(ctx) != (tools.Author{}) {
		return errors.New(what + " " + does + ", so it runs only from an icebath client, not from a chat app.")
	}
	return nil
}

// job runs one operation that downloads, runs, changes or deletes programs, held to the user of an icebath client the way
// PackageService holds it, and answers with the lines it wrote and how it ended. A wide operation changes the programs of every profile
// on this computer, so a connection held to one profile is refused it.
func (c commands) job(ctx context.Context, call *slash.Call, what string, wide bool, run func(r packages.Reporter) (bool, error)) (string,
	error) {
	if err := own(ctx, call, what, "installs or changes programs on the server's computer"); err != nil {
		return "", err
	}
	if wide {
		if err := packagesserver.Wide(ctx); err != nil {
			return "", err
		}
	}
	if err := packagesserver.Holds(ctx, what); err != nil {
		return "", err
	}
	w := &written{}
	ok, err := run(w)
	if err != nil {
		if message, known := c.verbs.Packages().Failed(err); known {
			err = errors.New(message)
		}
		return w.said(), err
	}
	if !ok {
		w.lines = append(w.lines, "✗ It did not finish. /programs history lists the steps that failed, and /programs log shows the output "+
			"of the last one.")
	}
	return w.said(), nil
}

// written collects the lines of an operation as the text of the answer. Progress is left out: the answer is read once the operation
// ends.
type written struct {
	lines []string
}

// Line keeps text, cleaned of control sequences, with a mark for what it is.
func (w *written) Line(text string, tone packages.Tone) {
	mark := map[packages.Tone]string{packages.ToneGood: "✓ ", packages.ToneWarn: "⚠ ", packages.ToneBad: "✗ ", packages.ToneDetail: "  "}[tone]
	w.lines = append(w.lines, mark+clean(text))
}

// Status drops progress, which the answer does not carry.
func (w *written) Status(string) {}

// Live reports true, so progress arrives as Status, which the answer drops, rather than as lines.
func (w *written) Live() bool { return true }

// said returns the lines kept.
func (w *written) said() string {
	if len(w.lines) == 0 {
		return "Nothing to do."
	}
	return strings.Join(w.lines, "\n")
}

// clean takes control sequences and hidden characters out of text that came from a download source, a package or a log.
func clean(text string) string {
	return safetext.CleanText(text)
}

// installing reads the words of /programs install: the programs to install, then those after without to leave out of default
// installs, the target after for, and trusted.
func installing(given slash.Given) (packages.InstallArgs, error) {
	var args packages.InstallArgs
	into := &args.Names
	for i := 0; i < len(given.Words); i++ {
		switch word := given.Words[i]; strings.ToLower(word) {
		case "without":
			into = &args.Without
		case "for":
			if i+1 >= len(given.Words) {
				return args, given.Wrong("Name the target after for, such as linux-arm64.")
			}
			i++
			args.Target = given.Words[i]
		case "trusted":
			args.Trust = true
		default:
			*into = append(*into, word)
		}
	}
	return args, nil
}

// environment reads the words of /programs environment: the name, the Python sets and PEP 508 requirements, and a project with its
// extras and groups.
func environment(given slash.Given) (packages.EnvironmentOptions, error) {
	if len(given.Words) == 0 {
		return packages.EnvironmentOptions{}, given.Wrong("Name the environment, then what it installs.")
	}
	options := packages.EnvironmentOptions{Name: given.Words[0], Explicit: true}
	var into *[]string
	for i := 1; i < len(given.Words); i++ {
		switch word := given.Words[i]; strings.ToLower(word) {
		case "project":
			if i+1 >= len(given.Words) {
				return options, given.Wrong("Name the project folder after project.")
			}
			i++
			options.Project, into = given.Words[i], nil
		case "extras":
			into = &options.Extras
		case "groups":
			into = &options.Groups
		default:
			switch {
			case into != nil:
				*into = append(*into, word)
			case options.Project != "":
				return options, given.Wrong("A project environment installs the project's locked dependencies, so name its extras or " +
					"groups after project, not " + strs.Typed(word) + ".")
			default:
				options.Requirements = append(options.Requirements, word)
			}
		}
	}
	if err := packagesserver.Environmental(options); err != nil {
		return options, given.Wrong(err.Error())
	}
	return options, nil
}

// standing names where a program stands in a few words.
func standing(p packages.Program) string {
	switch {
	case p.Kept && p.Size > 0:
		return "stored, " + strs.Size(float64(p.Size))
	case p.Kept:
		return "stored"
	}
	switch p.Standing {
	case packages.Unsupported:
		return "unavailable here"
	case packages.Broken:
		return "broken"
	case packages.Outdated:
		return strings.TrimSpace("outdated " + p.Version)
	case packages.Current:
		return strings.TrimSpace("installed " + p.Version)
	}
	switch {
	case p.Provided:
		return "supplied by the system"
	case p.Removed:
		return "removed"
	case !p.Optional && !p.Python:
		return "missing"
	}
	return "available"
}

// list answers with every program of cfg's profile by feature.
func (c commands) list(cfg *config.Config) (string, error) {
	programs, err := c.verbs.List(cfg)
	if err != nil {
		return "", err
	}
	if len(programs) == 0 {
		return "icebath manages no program for this profile.", nil
	}
	lines := []string{"Programs of " + cfg.Profile() + ":"}
	feature := ""
	for i, p := range programs {
		if i == 0 || p.Feature != feature {
			feature = p.Feature
			lines = append(lines, "", feature)
		}
		line := "- " + p.Title + " (`" + p.Name + "`): " + standing(p)
		if p.Python {
			line += ", Python set"
		}
		lines = append(lines, line+".")
	}
	return strings.Join(append(lines, "", "/programs show <program> says where one stands and what you can do to it."), "\n"), nil
}

// show answers with one program: where it stands, what it is for, where it is configured, and what can be done to it.
func (c commands) show(cfg *config.Config, name string) (string, error) {
	p, err := c.verbs.Program(cfg, name)
	if err != nil {
		return "", err
	}
	lines := []string{p.Title + " (`" + p.Name + "`): " + standing(p) + "."}
	if p.About != "" {
		lines = append(lines, strs.Full(p.About))
	}
	what := "Feature: " + p.Feature + "."
	if section := packagesserver.Section(cfg, p); section != "" {
		what += " /settings " + section + " configures it."
	}
	lines = append(lines, what)
	var versions []string
	if p.Version != "" {
		versions = append(versions, "installed "+p.Version)
	}
	if p.Pinned != "" {
		versions = append(versions, "pinned "+p.Pinned)
	}
	if p.Build != "" && p.Build != p.Pinned {
		versions = append(versions, "this build pins "+p.Build)
	}
	if len(versions) > 0 {
		lines = append(lines, "Version: "+strings.Join(versions, ", ")+".")
	}
	if len(p.NeededBy) > 0 {
		lines = append(lines, "Needed by "+strs.And(p.NeededBy)+".")
	}
	switch {
	case p.Used && p.Shared:
		lines = append(lines, "This profile and other profiles use it.")
	case p.Used:
		lines = append(lines, "This profile uses it.")
	case p.Shared:
		lines = append(lines, "Other profiles use it.")
	}
	if note := packagesserver.Note(p); note != "" {
		lines = append(lines, note)
	}
	if actions := packagesserver.Actions(p); len(actions) > 0 {
		lines = append(lines, "", "What you can do:")
		for _, action := range actions {
			line := "- /programs " + action.Verb + " " + p.Name
			if action.Verb == "pin" {
				line += " <version>"
			}
			lines = append(lines, line+": "+action.About+".")
		}
	}
	return strings.Join(lines, "\n"), nil
}

// updates answers with what an update would change.
func (c commands) updates(ctx context.Context, cfg *config.Config, names []string) (string, error) {
	plan, err := c.verbs.Packages().Updates(ctx, cfg, names)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, newer := range plan.Packages {
		switch {
		case newer.Failure != "":
			lines = append(lines, "✗ "+newer.Name+": "+strs.Full(clean(newer.Failure)))
		case newer.Rebuilt:
			lines = append(lines, "- "+newer.Name+" "+newer.Newest+" has refreshed downloads.")
		case newer.Pinned != "":
			lines = append(lines, "- "+newer.Name+" "+newer.Pinned+" → "+newer.Newest)
		default:
			lines = append(lines, "- "+newer.Name+" → "+newer.Newest)
		}
	}
	for _, group := range []struct {
		head  string
		names []string
	}{{"Python sets to bring up to date", plan.Sets}, {"Python packages", plan.Environments}, {"Node packages", plan.Node},
		{"Held back by the minimum release age", plan.Held}} {
		if len(group.names) > 0 {
			lines = append(lines, "- "+group.head+": "+strings.Join(group.names, ", "))
		}
	}
	changes := packagesserver.Changes(plan)
	if len(changes) == 0 {
		return strings.Join(append(lines, "✓ Everything is up to date."), "\n"), nil
	}
	return strings.Join(append(lines, "", "/programs update would "+strs.And(changes)+"."), "\n"), nil
}

// history answers with the profile's runs, newest first: each step, warning and refusal, and how the run ended.
func history(runs []*packages.Receipt) string {
	if len(runs) == 0 {
		return "Nothing has been installed, checked or updated yet."
	}
	var lines []string
	for _, run := range runs {
		ended := "failed"
		switch {
		case run.Running:
			ended = "still running"
		case run.Finished.IsZero():
			ended = "cut short when its server process stopped"
		case run.OK:
			ended = "succeeded"
		}
		about := "all programs"
		if len(run.Names) > 0 {
			about = strs.And(run.Names)
		}
		lines = append(lines, fmt.Sprintf("%s %s (%s): %s", run.Started.Local().Format("2006-01-02 15:04"), run.Kind, clean(about), ended))
		for _, step := range run.Steps {
			mark := "✓ "
			if !step.OK {
				mark = "✗ "
			}
			lines = append(lines, "  "+mark+clean(step.Name)+": "+strs.Line(clean(step.Detail)))
			if step.Log != "" {
				lines = append(lines, "      /programs log "+strs.Line(clean(step.Log)))
			}
		}
		for _, warning := range run.Warnings {
			lines = append(lines, "  ⚠ "+strs.Line(clean(warning)))
		}
		if run.Refusal != "" {
			lines = append(lines, "  ✗ "+strs.Line(clean(run.Refusal)))
		}
	}
	return strings.Join(lines, "\n")
}

// log answers with the end of the log at the path given, or of the last failed step when none is.
func (c commands) log(cfg *config.Config, words []string) (string, error) {
	path := strings.Join(words, " ")
	if path == "" {
		for _, run := range c.verbs.Packages().History(cfg) {
			for _, step := range slices.Backward(run.Steps) {
				if !step.OK && step.Log != "" && path == "" {
					path = step.Log
				}
			}
			if path != "" {
				break
			}
		}
		if path == "" {
			return "No step of this profile left a log of its output.", nil
		}
	}
	text, err := c.verbs.Packages().Log(cfg, path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(clean(text), "\n"), "\n")
	head := path + ":"
	if len(lines) > logLines {
		head = fmt.Sprintf("%s, the last %d of %d lines:", path, logLines, len(lines))
		lines = lines[len(lines)-logLines:]
	}
	return head + "\n" + strings.Join(lines, "\n"), nil
}

// env answers with the environment variables, one name=value per line.
func env(vars map[string]string) string {
	if len(vars) == 0 {
		return "The installed programs need no environment variables."
	}
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		lines = append(lines, name+"="+vars[name])
	}
	return strings.Join(lines, "\n")
}

// verify answers with the verification of every program, repairing the shared uv cache when asked.
func (c commands) verify(ctx context.Context, call *slash.Call, cfg *config.Config, given slash.Given) (string, error) {
	repair := false
	switch {
	case len(given.Words) == 0:
	case len(given.Words) == 1 && strings.EqualFold(given.Words[0], "repair"):
		repair = true
	default:
		return "", given.Wrong("/programs verify takes repair or nothing.")
	}
	if err := own(ctx, call, "/programs verify", "shows files of the server's computer"); err != nil {
		return "", err
	}
	if repair {
		if err := packagesserver.Wide(ctx); err != nil {
			return "", err
		}
		if err := packagesserver.Holds(ctx, "/programs verify repair"); err != nil {
			return "", err
		}
	}
	found, err := c.verbs.Packages().Verify(ctx, cfg, repair)
	if err != nil {
		if message, known := c.verbs.Packages().Failed(err); known {
			return "", errors.New(message)
		}
		return "", err
	}
	verdicts := map[packages.Verdict]string{packages.VerifiedOK: "verified", packages.VerifiedAbsent: "not installed",
		packages.VerifiedOutdated: "not the pinned version", packages.VerifiedBroken: "broken", packages.VerifiedTampered: "changed since it was installed",
		packages.VerifiedUnreadable: "unreadable", packages.VerifiedUnsupported: "unavailable here",
		packages.VerifiedProvided: "supplied by the system", packages.VerifiedStaged: "staged for another system"}
	var lines []string
	for _, p := range found.Programs {
		mark := "✓ "
		switch p.Verdict {
		case packages.VerifiedOK, packages.VerifiedProvided, packages.VerifiedStaged:
		case packages.VerifiedAbsent, packages.VerifiedUnsupported:
			mark = "  "
		default:
			mark = "✗ "
			if p.Optional {
				mark = "⚠ "
			}
		}
		line := mark + p.Name + ": " + verdicts[p.Verdict]
		if p.Version != "" {
			line += ", " + p.Version
		}
		if p.Detail != "" {
			line += ". " + strs.Line(clean(p.Detail))
		}
		lines = append(lines, line)
	}
	if found.Cache != "" {
		lines = append(lines, "", "Python download cache: "+found.Cache)
	}
	if len(found.Repaired) > 0 {
		lines = append(lines, "✓ Deleted the corrupt cached downloads of "+strs.And(found.Repaired)+".")
	}
	if len(found.Corrupt) > 0 {
		lines = append(lines, "✗ Corrupt cached downloads of "+strs.And(found.Corrupt)+". /programs verify repair deletes them.")
	}
	if found.CacheError != "" {
		lines = append(lines, "✗ "+strs.Full(clean(found.CacheError)))
	}
	if found.OK {
		lines = append(lines, "", "Every required program and the cache are intact.")
	} else {
		lines = append(lines, "", "Something is wrong. /programs check reinstalls broken programs.")
	}
	return strings.Join(lines, "\n"), nil
}

// resolve answers with where a command is found and every place checked.
func (c commands) resolve(cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) == 0 || len(given.Words) > 2 {
		return "", given.Wrong("Name the command, then the program that provides it when it is not the command's own name.")
	}
	program := ""
	if len(given.Words) == 2 {
		program = given.Words[1]
	}
	found, err := c.verbs.Packages().Resolve(cfg, given.Words[0], program)
	if err != nil {
		return "", err
	}
	lines := []string{given.Words[0] + " is not found."}
	if path := found.Path(); path != "" {
		lines = []string{given.Words[0] + " runs " + path + "."}
	}
	for _, place := range found.Candidates {
		line := "- " + place.Source + ": " + place.Value
		switch {
		case place.Excluded != "":
			line += ", left out: " + place.Excluded
		case place.Present:
			line += ", present"
		default:
			line += ", absent"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}
