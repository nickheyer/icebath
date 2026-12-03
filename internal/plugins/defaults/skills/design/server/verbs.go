package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	designconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of the slash commands the verbs are typed after
const (
	Command     = "design"
	Install     = "hallmark-install"
	InstallHook = "hallmark-install-hook"
)

// The words of /design, /hallmark-install and /hallmark-install-hook as sessions, the screen and the Connect service run them, answered in
// text a person reads
type Verbs struct {
	config *config.Config
	packs  *packs.Packs
}

// Who runs the words: the profile they act on, whether a chat app limits the person to some of its commands, who then reads alone, and
// the folder the session works in, the project /hallmark-install-hook acts on
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

const guide = "/design — the design skill packs: the Elephant-Goldfish Model, Hallmark and Impeccable\n" +
	"\n" +
	"  status                 Each pack, Impeccable's engine and Hallmark's lint\n" +
	"  on <pack>, off <pack>  Switch egm, hallmark or impeccable on or off for this profile\n" +
	"  engine                 Where Impeccable's engine is, or why none can run\n" +
	"  engine install         Download the engine the skill pins and check it\n" +
	"\n" +
	"/hallmark-install [--dry-run] [--force] [--remove]  Check Hallmark's themes and references, then switch it on\n" +
	"/hallmark-install-hook [--global] [--print] [--remove]  Lint what the agent writes against Hallmark\n" +
	"/impeccable <command> [target]  Run one of Impeccable's commands, such as polish or audit"

const installUsage = "/hallmark-install [--dry-run] [--force] [--remove]\n" +
	"  Switches Hallmark on for this profile, after checking every theme and reference.\n" +
	"  --dry-run  say what would change and change nothing\n" +
	"  --force    switch it on even if the checks find a problem\n" +
	"  --remove   switch Hallmark off"

const hookUsage = "/hallmark-install-hook [--global] [--print] [--remove]\n" +
	"  Lints what the agent writes in the project of this session against Hallmark.\n" +
	"  --global  lint in every project instead\n" +
	"  --print   say which settings it would set and set nothing\n" +
	"  --remove  stop linting there"

// What the lint covers, as Hallmark's own hook installer says it
const lintCovers = "It lints Hallmark .html and .css files, and .jsx, .tsx, .vue, .svelte and .astro files inside a project with a .hallmark " +
	"folder, as they are written. It advises and never blocks. Remove it with --remove."

// Runs a line of one of the commands for who typed it: the command first, its words after
func (v *Verbs) Line(ctx context.Context, from From, line string) (string, error) {
	command, rest, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "/")), " ")
	switch strings.ToLower(command) {
	case Command:
		return v.Run(ctx, from, rest)
	case Install:
		return v.Install(ctx, from, rest)
	case InstallHook:
		return v.InstallHook(ctx, from, rest)
	}
	return "", fmt.Errorf("The design skills have no command %s.", strs.Typed(command))
}

// Runs the words of /design, status when there are none
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return v.status(ctx, cfg), nil
	}
	verb := strings.ToLower(words[0].Text)
	rest := make([]string, 0, len(words)-1)
	for _, word := range words[1:] {
		rest = append(rest, word.Text)
	}
	reads := verb == "status" || verb == "engine" && len(rest) == 0 || slash.Helping(verb)
	if from.Limited && !reads {
		return "", errors.New("You may only read here: /design " + verb + " changes the settings of this profile or downloads to this " +
			"computer, which its owner does.")
	}
	usage := func(text string) error { return slash.Wrong(Command, text, "Give what it takes after it.") }
	switch {
	case slash.Helping(verb):
		return guide, nil
	case verb == "status":
		return v.status(ctx, cfg), nil
	case verb == "on" || verb == "off":
		if len(rest) != 1 {
			return "", usage(verb + " <egm|hallmark|impeccable>")
		}
		pack, ok := packs.Find(rest[0])
		if !ok {
			return "", fmt.Errorf("There is no design pack %s. They are egm, hallmark and impeccable.", strs.Typed(rest[0]))
		}
		if err := v.Pack(cfg, pack.Name, verb == "on"); err != nil {
			return "", err
		}
		return pack.Title + " is " + verb + " for this profile.", nil
	case verb == "engine":
		install := len(rest) == 1 && strings.EqualFold(rest[0], "install")
		if len(rest) > 0 && !install {
			return "", usage("engine [install]")
		}
		report, err := v.Engine(ctx, cfg, install)
		if err != nil {
			return "", err
		}
		return engineText(report), nil
	}
	return "", fmt.Errorf("/design has no verb %s. /design help lists them.", strs.Typed(words[0].Text))
}

// Switches a pack on or off for the profile
func (v *Verbs) Pack(cfg *config.Config, name string, on bool) error {
	pack, ok := packs.Find(name)
	if !ok {
		return fmt.Errorf("There is no design pack %s.", strs.Typed(name))
	}
	return cfg.Set(pack.Key, on)
}

// Impeccable's engine as the search finds it, downloaded and checked first when asked
type EngineReport struct {
	Engine engine.Engine
	Pinned string
	Asset  string
	Cache  string
	Passed []string
	// Why none can run, nil when one can
	Err error
}

// Where Impeccable's engine is, or why none can run; downloaded and checked first when install is asked and none is here
func (v *Verbs) Engine(ctx context.Context, cfg *config.Config, install bool) (EngineReport, error) {
	resolver, found, passed, err := v.packs.Engine(ctx, cfg, install)
	if resolver == nil {
		return EngineReport{}, err
	}
	return EngineReport{Engine: found, Pinned: resolver.Pinned(), Asset: resolver.Asset(), Cache: resolver.Cache(), Passed: passed, Err: err}, nil
}

// Words of where an engine was found
var sources = map[string]string{engine.Named: "the program the settings name", engine.Bundled: "the build the skill ships",
	engine.Home: "the one Impeccable's installer put in your home folder", engine.Cached: "a checked download",
	engine.Path: "the one on the search path", engine.Downloaded: "downloaded and checked just now"}

func engineText(report EngineReport) string {
	if report.Err != nil {
		return report.Err.Error() + "\n/design engine install downloads engine " + report.Pinned + " (" + report.Asset + ") and checks it " +
			"against the digest the skill pins."
	}
	said := "Impeccable's engine is " + report.Engine.Program + ", " + sources[report.Engine.Source] + "."
	if report.Engine.Version != "" {
		said += " It says it is engine " + report.Engine.Version + "; the skill pins " + report.Pinned + "."
	}
	for _, passed := range report.Passed {
		said += "\n" + passed
	}
	return said
}

// Each pack and whether it is on, Impeccable's engine and checks, and Hallmark's lint
func (v *Verbs) status(ctx context.Context, cfg *config.Config) string {
	var lines []string
	for _, pack := range packs.List() {
		state := "off"
		if cfg.GetBool(pack.Key) {
			state = "on"
		}
		line := fmt.Sprintf("%s %s is %s. %s", pack.Title, pack.Manifest.Version, state, pack.About)
		if pack.Manifest.License != "" {
			line += " Licence: " + pack.Manifest.License + "."
		}
		lines = append(lines, line)
	}
	if packs.On(cfg, packs.Impeccable) {
		if report, err := v.Engine(ctx, cfg, false); err != nil {
			lines = append(lines, err.Error())
		} else if report.Err != nil {
			lines = append(lines, "Impeccable's engine "+report.Pinned+" is not on this computer, so its checks wait for it. /design engine "+
				"install downloads it.")
		} else {
			lines = append(lines, "Impeccable's engine is "+report.Engine.Program+", "+sources[report.Engine.Source]+".")
		}
		if packs.HooksOff(cfg) {
			lines = append(lines, "Impeccable's checks of what the agent writes are off.")
		}
	}
	if packs.On(cfg, packs.Hallmark) {
		lint := cfg.GetStringSlice(designconfig.HallmarkLintProjects)
		switch {
		case cfg.GetBool(designconfig.HallmarkLint):
			lines = append(lines, "Hallmark's lint runs in every project.")
		case len(lint) > 0:
			lines = append(lines, "Hallmark's lint runs in "+strs.And(lint)+".")
		default:
			lines = append(lines, "Hallmark's lint runs nowhere. /hallmark-install-hook runs it in the project of a session.")
		}
		if _, ok := v.packs.Node(); !ok {
			lines = append(lines, "Node, which Hallmark's scripts run on, is not installed yet.")
		}
	}
	return strings.Join(lines, "\n")
}

// The flags a command was given, each once, a word asking for help as help; and the words it does not take
func flags(line string, allowed ...string) (map[string]bool, []string) {
	out := map[string]bool{}
	var unknown []string
	for _, word := range strings.Fields(line) {
		switch {
		case slash.Helping(word):
			out["help"] = true
		case slices.Contains(allowed, word):
			out[word] = true
		default:
			unknown = append(unknown, word)
		}
	}
	return out, unknown
}

// Runs one of Hallmark's scripts with Node installed when it is not there, as a person asked: whether it ended well, and what it printed
func (v *Verbs) gate(ctx context.Context, cfg *config.Config, script string, args ...string) (bool, string, error) {
	cmd, err := v.packs.Hallmark(ctx, cfg, true, script, args...)
	if err != nil {
		return false, "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	failed := cmd.Run()
	said := strings.TrimSpace(stdout.String())
	if said == "" {
		said = strings.TrimSpace(stderr.String())
	}
	return failed == nil, said, nil
}

// Runs /hallmark-install: checks every theme and reference of Hallmark with its own scripts, then switches it on for the profile; or
// switches it off
func (v *Verbs) Install(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	has, unknown := flags(line, "--dry-run", "--force", "--remove")
	var out strings.Builder
	if has["help"] || len(unknown) > 0 {
		if len(unknown) > 0 {
			fmt.Fprintf(&out, "Unknown option: %s\n\n", strings.Join(unknown, " "))
		}
		return out.String() + installUsage, nil
	}
	if from.Limited {
		return "", errors.New("You may only read here: /hallmark-install changes the settings of this profile, which its owner does.")
	}
	dry := has["--dry-run"]
	if has["--remove"] {
		out.WriteString("Removing Hallmark from this profile:\n")
		if dry {
			out.WriteString("  would switch Hallmark off\n")
			return out.String(), nil
		}
		if err := cfg.Set(designconfig.Hallmark, false); err != nil {
			return out.String(), err
		}
		out.WriteString("  Hallmark is off.\n")
		return out.String(), nil
	}
	tree, err := v.packs.Tree(cfg)
	if err != nil {
		return "", err
	}
	if !dry {
		if ok, said, err := v.gate(ctx, cfg, "theme", "index"); err != nil {
			return "", err
		} else if !ok {
			out.WriteString("  The theme index could not be rebuilt: " + strs.Head(said, 200) + "\n")
		}
	}
	themes := []string{"validate"}
	for _, rel := range payload.HallmarkThemes() {
		themes = append(themes, tree.Payload(rel))
	}
	clean := true
	for _, gate := range []struct {
		label, script string
		args          []string
	}{{"refcheck", "refcheck", []string{"--errors"}}, {"theme validate", "theme", themes}} {
		ok, said, err := v.gate(ctx, cfg, gate.script, gate.args...)
		if err != nil {
			return "", err
		}
		if !ok {
			fmt.Fprintf(&out, "\n%s failed:\n%s\n", gate.label, said)
			clean = false
		}
	}
	if !clean && !has["--force"] {
		out.WriteString("\nNothing was switched on. Fix the findings above, or give --force to switch Hallmark on anyway.\n")
		return out.String(), nil
	}
	suffix := ""
	if dry {
		suffix = " (dry run)"
	}
	fmt.Fprintf(&out, "Hallmark installer%s · files: %s\n\nicebath:\n", suffix, tree.Payload(payload.HallmarkSkill))
	if dry {
		fmt.Fprintf(&out, "  would switch Hallmark on in the settings of the profile %s\n", cfg.Profile())
	} else {
		if err := cfg.Set(designconfig.Hallmark, true); err != nil {
			return out.String(), err
		}
		fmt.Fprintf(&out, "  switched on in the settings of the profile %s\n", cfg.Profile())
	}
	out.WriteString("\nDone. Load it with /hallmark:hallmark.\n")
	return out.String(), nil
}

// Runs /hallmark-install-hook: runs Hallmark's lint on what the agent writes in the project of the session, or in every project; says
// which settings that sets; or stops it
func (v *Verbs) InstallHook(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	has, unknown := flags(line, "--global", "--print", "--remove")
	if has["help"] || len(unknown) > 0 {
		if len(unknown) > 0 {
			return "Unknown option: " + strings.Join(unknown, " ") + "\n\n" + hookUsage, nil
		}
		return hookUsage, nil
	}
	global := has["--global"]
	project := ""
	if !global {
		if from.Cwd == "" {
			return "", errors.New("/hallmark-install-hook acts on the project a session works in, and this one works in none. Give --global " +
				"to lint in every project.")
		}
		project = filepath.Clean(fsx.ExpandHome(from.Cwd))
	}
	if from.Limited && !has["--print"] {
		return "", errors.New("You may only read here: /hallmark-install-hook changes the settings of this profile, which its owner does.")
	}
	scope := "every project of the profile " + cfg.Profile()
	if !global {
		scope = project + " for the profile " + cfg.Profile()
	}
	projects := cfg.GetStringSlice(designconfig.HallmarkLintProjects)
	without := make([]string, 0, len(projects))
	listed := false
	for _, p := range projects {
		if filepath.Clean(fsx.ExpandHome(p)) == project {
			listed = true
			continue
		}
		without = append(without, p)
	}
	if has["--print"] {
		if global {
			return "# set in the settings of the profile " + cfg.Profile() + ":\n" + designconfig.HallmarkLint + ": true\n", nil
		}
		next := append(slices.Clone(without), project)
		slices.Sort(next)
		lines := []string{"# set in the settings of the profile " + cfg.Profile() + ":", designconfig.HallmarkLintProjects + ":"}
		for _, p := range next {
			lines = append(lines, "  - "+p)
		}
		return strings.Join(lines, "\n") + "\n", nil
	}
	if has["--remove"] {
		if global && !cfg.GetBool(designconfig.HallmarkLint) || !global && !listed {
			return "No Hallmark lint runs in " + scope + "; nothing to remove.\n", nil
		}
		if global {
			err = cfg.Set(designconfig.HallmarkLint, false)
		} else {
			err = cfg.Set(designconfig.HallmarkLintProjects, without)
		}
		if err != nil {
			return "", err
		}
		return "Removed Hallmark's lint from " + scope + ".\n", nil
	}
	if global {
		err = cfg.Set(designconfig.HallmarkLint, true)
	} else {
		next := append(without, project)
		slices.Sort(next)
		err = cfg.Set(designconfig.HallmarkLintProjects, next)
	}
	if err != nil {
		return "", err
	}
	said := "Hallmark's lint now runs on what the agent writes in " + scope + ".\n" + lintCovers + "\n"
	if !packs.On(cfg, packs.Hallmark) {
		said += "Hallmark is off for this profile, so the lint waits until /hallmark-install switches it on.\n"
	}
	if _, ok := v.packs.Node(); !ok {
		if _, err := v.packs.Hallmark(ctx, cfg, true, "lint-hook"); err != nil {
			said += "Node, which the lint runs on, could not be set up, so the lint waits for it: " + err.Error() + "\n"
		}
	}
	return said, nil
}
