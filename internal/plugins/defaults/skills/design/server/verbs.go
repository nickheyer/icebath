package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Slash command names handled by Verbs.
const (
	Command     = "design"
	Install     = "hallmark-install"
	InstallHook = "hallmark-install-hook"
)

// Verbs implements /design, /hallmark-install, and /hallmark-install-hook for the slash commands and the Connect service.
type Verbs struct {
	config *config.Config
	packs  *packs.Packs
}

// From identifies the caller's profile, whether chat permissions limit available mutations, and the session working folder.
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

const guide = "/design: manage Elephant-Goldfish Model, Hallmark and Impeccable skill packs\n" +
	"\n" +
	"  status                 Show pack status, Impeccable's engine and Hallmark lint status\n" +
	"  on <pack>, off <pack>  Enable or disable egm, hallmark or impeccable for this profile\n" +
	"  engine                 Show the Impeccable engine location or startup issue\n" +
	"  engine install         Download and verify the engine version required by the skill\n" +
	"\n" +
	"/hallmark-install [--dry-run] [--force] [--remove]  Check Hallmark themes and references, then enable it\n" +
	"/hallmark-install-hook [--global] [--print] [--remove]  Lint agent edits with Hallmark\n" +
	"/impeccable <command> [target]  Run an Impeccable command, such as polish or audit"

const installUsage = "/hallmark-install [--dry-run] [--force] [--remove]\n" +
	"  Enables Hallmark for this profile after checking every theme and reference.\n" +
	"  --dry-run  preview changes without modifying settings\n" +
	"  --force    enable even if checks fail\n" +
	"  --remove   disable Hallmark"

const hookUsage = "/hallmark-install-hook [--global] [--print] [--remove]\n" +
	"  Lint agent-written files in the session project against Hallmark.\n" +
	"  --global  lint across all projects\n" +
	"  --print   print settings without modifying them\n" +
	"  --remove  disable linting"

// lintCovers describes the file types covered by Hallmark lint.
const lintCovers = "Lints Hallmark .html and .css files, and .jsx, .tsx, .vue, .svelte, and .astro files in projects containing a .hallmark " +
	"folder. Reports issues without blocking edits. Remove with --remove."

// Line dispatches a full slash command line.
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
	return "", fmt.Errorf("Unknown design skills command: %s.", strs.Typed(command))
}

// Run handles the /design verbs, defaulting to status.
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
		return "", errors.New("Read-only here: /design " + verb + " modifies profile settings or local files, which requires owner access.")
	}
	usage := func(text string) error { return slash.Wrong(Command, text, "Provide the required arguments.") }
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
			return "", fmt.Errorf("Unknown design pack %s. Valid packs: egm, hallmark, impeccable.", strs.Typed(rest[0]))
		}
		if verb == "on" {
			if err := lowers(ctx, "/design on "+pack.Name); err != nil {
				return "", err
			}
		}
		if err := v.Pack(cfg, pack.Name, verb == "on"); err != nil {
			return "", err
		}
		return pack.Title + " is now " + verb + " for this profile.", nil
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
	return "", fmt.Errorf("/design has no verb %s. Run /design help for usage.", strs.Typed(words[0].Text))
}

// lowers refuses what, which turns a design pack on (/design on, /hallmark-install, DesignService.Pack), to a sender who may not lower a
// protection (tools.GuardOf), and holds a client calling through DesignService as a guard holds it (server.Demand): a pack's skills steer
// the agent and its edit checks run programs, as SkillsService.Toggle is held. Turning a pack off is always allowed, and installing the
// pinned, checksum-verified Impeccable engine acts only for a pack already on.
func lowers(ctx context.Context, what string) error {
	if why := tools.GuardOf(ctx); why != "" {
		return errors.New(what + " gives the agent new skills or a program to run, so it was not run. " + why)
	}
	return server.Demand(ctx, server.CanLower, what)
}

// Pack enables or disables a design pack for the profile.
func (v *Verbs) Pack(cfg *config.Config, name string, on bool) error {
	pack, ok := packs.Find(name)
	if !ok {
		return fmt.Errorf("Unknown design pack %s.", strs.Typed(name))
	}
	return cfg.Set(pack.Key, on)
}

// EngineReport describes the Impeccable engine resolution state.
type EngineReport struct {
	Engine engine.Engine
	Pinned string
	Asset  string
	Cache  string
	Passed []string
	// Resolution error, or nil if an engine is ready.
	Err error
}

// Engine resolves the Impeccable engine, optionally downloading and verifying it if missing.
func (v *Verbs) Engine(ctx context.Context, cfg *config.Config, install bool) (EngineReport, error) {
	resolver, found, passed, err := v.packs.Engine(ctx, cfg, install)
	if resolver == nil {
		return EngineReport{}, err
	}
	return EngineReport{Engine: found, Pinned: resolver.Pinned(), Asset: resolver.Asset(), Cache: resolver.Cache(), Passed: passed, Err: err}, nil
}

// Descriptions of where the Impeccable engine was found, built on first use.
var sources = sync.OnceValue(func() map[string]string {
	return map[string]string{engine.Named: "configured in settings", engine.Bundled: "bundled with the skill",
		engine.Home: "installed in your home folder", engine.Cached: "a verified cached download",
		engine.Path: "found on PATH", engine.Downloaded: "downloaded and verified"}
})

func engineText(report EngineReport) string {
	if report.Err != nil {
		return report.Err.Error() + "\n/design engine install downloads engine " + report.Pinned + " (" + report.Asset + ") and verifies " +
			"its checksum."
	}
	said := "Impeccable engine: " + report.Engine.Program + " (" + sources()[report.Engine.Source] + ")."
	if report.Engine.Version != "" {
		said += " Reported version: " + report.Engine.Version + " (pinned: " + report.Pinned + ")."
	}
	for _, passed := range report.Passed {
		said += "\n" + passed
	}
	return said
}

// status formats the current pack, engine, and Hallmark lint status.
func (v *Verbs) status(ctx context.Context, cfg *config.Config) string {
	var lines []string
	manifests := v.packs.Manifests(cfg)
	for _, pack := range packs.List() {
		state := "off"
		if cfg.GetBool(pack.Key) {
			state = "on"
		}
		manifest := manifests[pack.Name]
		line := fmt.Sprintf("%s %s is %s. %s", pack.Title, manifest.Version, state, pack.About)
		if manifest.License != "" {
			line += " License: " + manifest.License + "."
		}
		lines = append(lines, line)
	}
	if packs.On(cfg, packs.Impeccable) {
		if report, err := v.Engine(ctx, cfg, false); err != nil {
			lines = append(lines, err.Error())
		} else if report.Err != nil {
			lines = append(lines, "Impeccable engine "+report.Pinned+" is not installed, so edit checks are skipped until it is. Run "+
				"/design engine install to download it.")
		} else {
			lines = append(lines, "Impeccable engine: "+report.Engine.Program+" ("+sources()[report.Engine.Source]+").")
		}
		if packs.HooksOff(cfg) {
			lines = append(lines, "Impeccable edit checks are disabled.")
		}
	}
	if packs.On(cfg, packs.Hallmark) {
		lint := cfg.GetStringSlice(designconfig.HallmarkLintProjects)
		switch {
		case cfg.GetBool(designconfig.HallmarkLint):
			lines = append(lines, "Hallmark lint is enabled for all projects.")
		case len(lint) > 0:
			lines = append(lines, "Hallmark lint is enabled for "+strs.And(lint)+".")
		default:
			lines = append(lines, "Hallmark lint is disabled. Run /hallmark-install-hook to enable it in the current project.")
		}
		if _, ok := v.packs.Node(); !ok {
			lines = append(lines, "Node is not installed yet, and Hallmark scripts require it. /hallmark-install installs it.")
		}
	}
	return strings.Join(lines, "\n")
}

// flags parses recognized command flags and returns unknown tokens.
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

// gate executes a Hallmark script (installing Node if needed) and returns whether it succeeded and its output.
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

// Install runs /hallmark-install to validate Hallmark themes and references and enable or disable Hallmark.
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
		return "", errors.New("Read-only here: /hallmark-install modifies profile settings, which requires owner access.")
	}
	dry := has["--dry-run"]
	if has["--remove"] {
		out.WriteString("Removing Hallmark from this profile:\n")
		if dry {
			out.WriteString("  would disable Hallmark\n")
			return out.String(), nil
		}
		if err := cfg.Set(designconfig.Hallmark, false); err != nil {
			return out.String(), err
		}
		out.WriteString("  Hallmark is disabled.\n")
		return out.String(), nil
	}
	if !dry {
		if err := lowers(ctx, "/hallmark-install"); err != nil {
			return "", err
		}
	}
	tree, err := v.packs.Tree(cfg)
	if err != nil {
		return "", err
	}
	if !dry {
		if ok, said, err := v.gate(ctx, cfg, "theme", "index"); err != nil {
			return "", err
		} else if !ok {
			out.WriteString("  Failed to rebuild theme index: " + said + "\n")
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
		out.WriteString("\nNo changes made. Fix the errors above or pass --force to enable Hallmark anyway.\n")
		return out.String(), nil
	}
	suffix := ""
	if dry {
		suffix = " (dry run)"
	}
	fmt.Fprintf(&out, "Hallmark installer%s · files: %s\n\nicebath:\n", suffix, tree.Payload(payload.HallmarkSkill))
	if dry {
		fmt.Fprintf(&out, "  would enable Hallmark in profile %s\n", cfg.Profile())
	} else {
		if err := cfg.Set(designconfig.Hallmark, true); err != nil {
			return out.String(), err
		}
		fmt.Fprintf(&out, "  enabled in profile %s\n", cfg.Profile())
	}
	out.WriteString("\nDone. Load it with /hallmark:hallmark.\n")
	return out.String(), nil
}

// InstallHook runs /hallmark-install-hook to enable or disable Hallmark linting for a project or globally.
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
			return "", errors.New("/hallmark-install-hook requires a session working folder. Pass --global to lint across all projects.")
		}
		project = filepath.Clean(fsx.ExpandHome(from.Cwd))
	}
	if from.Limited && !has["--print"] {
		return "", errors.New("Read-only here: /hallmark-install-hook modifies profile settings, which requires owner access.")
	}
	scope := "every project in profile " + cfg.Profile()
	if !global {
		scope = project + " for profile " + cfg.Profile()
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
			return "# set in profile " + cfg.Profile() + ":\n" + designconfig.HallmarkLint + ": true\n", nil
		}
		next := append(slices.Clone(without), project)
		slices.Sort(next)
		lines := []string{"# set in profile " + cfg.Profile() + ":", designconfig.HallmarkLintProjects + ":"}
		for _, p := range next {
			lines = append(lines, "  - "+p)
		}
		return strings.Join(lines, "\n") + "\n", nil
	}
	if has["--remove"] {
		if global && !cfg.GetBool(designconfig.HallmarkLint) || !global && !listed {
			return "Hallmark lint is not enabled in " + scope + ", so nothing was removed.\n", nil
		}
		if global {
			err = cfg.Set(designconfig.HallmarkLint, false)
		} else {
			err = cfg.Set(designconfig.HallmarkLintProjects, without)
		}
		if err != nil {
			return "", err
		}
		return "Disabled Hallmark lint in " + scope + ".\n", nil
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
	said := "Hallmark lint is now enabled for agent writes in " + scope + ".\n" + lintCovers + "\n"
	if !packs.On(cfg, packs.Hallmark) {
		said += "Hallmark is disabled for this profile, so linting will not run until /hallmark-install enables it.\n"
	}
	if _, ok := v.packs.Node(); !ok {
		if _, err := v.packs.Hallmark(ctx, cfg, true, "lint-hook"); err != nil {
			said += "Node could not be installed for Hallmark lint, so linting is skipped until Node is available: " + err.Error() + "\n"
		}
	}
	return said, nil
}
