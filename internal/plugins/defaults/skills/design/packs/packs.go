// Package packs manages configuration, materialization, tool execution, and check tallies for the design skill packs.
package packs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Pack identifiers and skill namespaces.
const (
	EGM        = "egm"
	Hallmark   = "hallmark"
	Impeccable = "impeccable"
)

// Names lists all design packs in display order.
var Names = []string{EGM, Hallmark, Impeccable}

// Pack describes a design skill pack. Its upstream manifest comes from Packs.Manifests.
type Pack struct {
	Name  string
	Title string
	// Short one-sentence summary.
	About string
	// Config key enabling the pack.
	Key string
}

// List returns all design packs in display order. It reads nothing, so finding or toggling a pack never decodes the embedded payload.
func List() []Pack {
	return []Pack{
		{Name: EGM, Title: "Elephant-Goldfish Model", Key: keys()[EGM],
			About: "Drafts design documents and reviews them using reviewers in fresh subagents."},
		{Name: Hallmark, Title: "Hallmark", Key: keys()[Hallmark],
			About: "Designs pages with human-crafted themes and enforces rules via lint."},
		{Name: Impeccable, Title: "Impeccable", Key: keys()[Impeccable],
			About: "Designs, critiques, and polishes interfaces with checks on agent-written pages."},
	}
}

// Config keys controlling each pack, built on first use.
var keys = sync.OnceValue(func() map[string]string {
	return map[string]string{EGM: designconfig.EGM, Hallmark: designconfig.Hallmark, Impeccable: designconfig.Impeccable}
})

// Find looks up a pack by name (case-insensitive).
func Find(name string) (Pack, bool) {
	for _, p := range List() {
		if strings.EqualFold(p.Name, strings.TrimSpace(name)) {
			return p, true
		}
	}
	return Pack{}, false
}

// On reports whether the named pack is enabled in cfg.
func On(cfg *config.Config, name string) bool {
	key, ok := keys()[name]
	return ok && cfg.GetBool(key)
}

// HooksOff reports whether Impeccable checks are disabled by settings or environment.
func HooksOff(cfg *config.Config) bool {
	return hooksOffEnv(cfg) || !cfg.GetBool(designconfig.ImpeccableHooks)
}

// hooksOffEnv reports whether IMPECCABLE_HOOK_DISABLED disables Impeccable checks.
func hooksOffEnv(cfg *config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(cfg.Getenv(designconfig.HooksOffEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Overrides returns human-readable notices for environment variables overriding design pack settings.
func Overrides(cfg *config.Config) []string {
	var out []string
	if hooksOffEnv(cfg) {
		out = append(out, designconfig.HooksOffEnv+" disables Impeccable checks.")
	}
	if cfg.Getenv(designconfig.EngineEnv) != "" {
		out = append(out, designconfig.EngineEnv+" overrides the Impeccable engine binary.")
	}
	if cfg.Getenv(designconfig.HomeEnv) != "" {
		out = append(out, designconfig.HomeEnv+" overrides the Impeccable engine folder.")
	}
	if cfg.Getenv("IMPECCABLE_DOWNLOAD_BASE") != "" {
		out = append(out, "IMPECCABLE_DOWNLOAD_BASE overrides the Impeccable engine download URL.")
	}
	return out
}

// LintOn reports whether Hallmark linting is enabled for cwd globally or by project list.
func LintOn(cfg *config.Config, cwd string) bool {
	if !On(cfg, Hallmark) {
		return false
	}
	if cfg.GetBool(designconfig.HallmarkLint) {
		return true
	}
	return LintProject(cfg, cwd) != ""
}

// LintProject returns the configured Hallmark lint root containing cwd, or empty if none.
func LintProject(cfg *config.Config, cwd string) string {
	if cwd == "" {
		return ""
	}
	for _, project := range cfg.GetStringSlice(designconfig.HallmarkLintProjects) {
		root := filepath.Clean(fsx.ExpandHome(project))
		if rel, err := filepath.Rel(root, cwd); err == nil && filepath.IsLocal(rel) {
			return root
		}
	}
	return ""
}

// Tally records the count for a design check and outcome.
type Tally struct {
	Check   string
	Outcome string
	Count   int
}

// Check outcome values.
const (
	// Check reported findings to the agent.
	Found = "found"
	// Check reported no issues.
	Clean = "clean"
	// Check blocked the reply until findings are resolved.
	Held = "held"
	// Check failed to execute.
	Failed = "failed"
)

// Check identifiers.
const (
	ImpeccableEdit = "impeccable_edit"
	ImpeccableStop = "impeccable_stop"
	HallmarkLint   = "hallmark_lint"
)

// Display titles and outcome labels for check tallies, built on first use.
var (
	CheckTitles = sync.OnceValue(func() map[string]string {
		return map[string]string{ImpeccableEdit: "Impeccable on writes", ImpeccableStop: "Impeccable before replies end",
			HallmarkLint: "Hallmark lint"}
	})
	OutcomeWords = sync.OnceValue(func() map[string]string {
		return map[string]string{Found: "found issues", Clean: "clean", Held: "blocked reply", Failed: "failed"}
	})
)

// Said returns human-readable tally summaries keyed by check title.
func (p *Packs) Said() map[string]string {
	said := map[string][]string{}
	titles, words := CheckTitles(), OutcomeWords()
	for _, t := range p.Tallies() {
		said[titles[t.Check]] = append(said[titles[t.Check]], strconv.Itoa(t.Count)+" "+words[t.Outcome])
	}
	out := make(map[string]string, len(said))
	for title, parts := range said {
		out[title] = strings.Join(parts, ", ")
	}
	return out
}

// Packs manages shared state for the design skill packs.
type Packs struct {
	terminal *terminal.Terminal
	packages *packages.Packages
	skills   *skills.Registry
	mu       sync.Mutex
	tallies  map[[2]string]int
	// Last Impeccable launcher used per session, reused by the stop hook.
	launchers map[string]launched
	// Materialized pack tree and this process's serving lock on it
	trees payload.Trees
}

// launched records a session's launcher path and whether it belongs to the materialized tree.
type launched struct {
	launcher string
	ours     bool
}

func New(term *terminal.Terminal, pm *packages.Packages, skillset *skills.Registry) *Packs {
	return &Packs{terminal: term, packages: pm, skills: skillset, tallies: map[[2]string]int{}, launchers: map[string]launched{}}
}

// Skills returns the skill registry.
func (p *Packs) Skills() *skills.Registry {
	return p.skills
}

// Tree returns the materialized design pack tree, writing it if missing. Callers ask for it when they need the tree on disk, never to
// list sources.
func (p *Packs) Tree(cfg *config.Config) (*payload.Tree, error) {
	tree, err := p.trees.Materialize(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to write design skill files to %s: %w", payload.Folder(cfg), err)
	}
	return tree, nil
}

// Manifests returns each pack's upstream plugin manifest by pack name, read once per process from the pack tree on disk when it is
// complete and from the embedded payload otherwise. A manifest that cannot be read is empty.
func (p *Packs) Manifests(cfg *config.Config) map[string]payload.Manifest {
	egm, hallmark, impeccable := p.trees.Manifests(cfg)
	return map[string]payload.Manifest{EGM: egm, Hallmark: hallmark, Impeccable: impeccable}
}

// Usage returns the Impeccable skill description and /impeccable argument hint, read once per process from the pack tree on disk when it
// is complete and from the embedded payload otherwise.
func (p *Packs) Usage(cfg *config.Config) (description, argument string, err error) {
	return p.trees.Usage(cfg)
}

// Env returns the child process environment for pack commands.
func (p *Packs) Env(cfg *config.Config) map[string]string {
	if p.terminal == nil {
		return cfg.Environ()
	}
	return p.terminal.ChildEnv(cfg, nil)
}

// Resolver returns an Impeccable engine resolver for the materialized tree.
func (p *Packs) Resolver(cfg *config.Config) (*engine.Resolver, error) {
	tree, err := p.Tree(cfg)
	if err != nil {
		return nil, err
	}
	return p.resolver(cfg, tree.ImpeccableScripts()), nil
}

func (p *Packs) resolver(cfg *config.Config, scripts string) *engine.Resolver {
	return &engine.Resolver{Scripts: scripts, Env: p.Env(cfg), Named: strings.TrimSpace(cfg.GetString(designconfig.ImpeccableEngine)),
		Folder: strings.TrimSpace(cfg.GetString(designconfig.ImpeccableHome))}
}

// File tracking downloaded engine binaries for uninstallation.
const downloads = "engines.txt"

// Engine locates or (when install is true) downloads and verifies the Impeccable engine, returning skipped candidates and any error.
func (p *Packs) Engine(ctx context.Context, cfg *config.Config, install bool) (*engine.Resolver, engine.Engine, []string, error) {
	resolver, err := p.Resolver(cfg)
	if err != nil {
		return nil, engine.Engine{}, nil, err
	}
	found, passed, err := resolver.Find(ctx)
	if err == nil || !install {
		return resolver, found, passed, err
	}
	found, err = resolver.Install(ctx)
	if err == nil && found.Source == engine.Downloaded {
		p.record(cfg, found.Program)
	}
	return resolver, found, passed, err
}

// record appends a downloaded engine path to the uninstall tracking file.
func (p *Packs) record(cfg *config.Config, program string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	listed := Downloads(cfg)
	if slices.Contains(listed, program) {
		return
	}
	file := filepath.Join(payload.Folder(cfg), downloads)
	if err := fsx.Write(file, []byte(strings.Join(append(listed, program), "\n")+"\n"), 0o600); err != nil {
		log.Warn().Err(err).Str("file", file).Msg("design skills: failed to record downloaded engine for uninstall")
	}
}

// Downloads returns existing downloaded engine paths listed in the tracking file.
func Downloads(cfg *config.Config) []string {
	data, err := os.ReadFile(filepath.Join(payload.Folder(cfg), downloads))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && fsx.IsFile(line) && !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return out
}

// Hallmark builds a command to execute a Hallmark script under Node, installing Node if explicit or auto-allowed.
func (p *Packs) Hallmark(ctx context.Context, cfg *config.Config, explicit bool, script string, args ...string) (*exec.Cmd, error) {
	rel, err := payload.HallmarkScript(script)
	if err != nil {
		return nil, err
	}
	tree, err := p.Tree(cfg)
	if err != nil {
		return nil, err
	}
	if p.packages == nil {
		return nil, errors.New("Hallmark scripts require Node, which cannot be installed in this environment.")
	}
	runner, err := p.packages.Ensure(ctx, cfg, packages.Node, packages.Ensuring{Base: p.Env(cfg), Explicit: explicit})
	if err != nil {
		return nil, fmt.Errorf("Hallmark scripts require Node, which failed to install: %w", err)
	}
	return runner.Command(ctx, "node", append([]string{tree.Payload(rel)}, args...)...), nil
}

// Node returns the installed Node binary path if available, without installing it.
func (p *Packs) Node() (string, bool) {
	if p.packages == nil {
		return "", false
	}
	installed, err := p.packages.Installed(packages.Node, true)
	if err != nil || installed == nil || installed.Binary == "" {
		return "", false
	}
	return installed.Binary, true
}

// Project skill folders searched for custom Impeccable launchers, each as its two path elements.
var projectSkills = [...][2]string{{".icebath", "skills"}, {".agents", "skills"}}

// Launcher returns the Impeccable launcher for start (checking trusted project folders, profile skills, and the materialized tree) and
// whether it belongs to the materialized tree.
func (p *Packs) Launcher(cfg *config.Config, start string) (string, bool) {
	rel := filepath.Join("impeccable", "scripts", payload.Launcher())
	scope := p.skills.Scope(cfg, "")
	current, err := filepath.Abs(start)
	if err != nil {
		current = start
	}
	for current != "" {
		for _, dir := range projectSkills {
			if candidate := filepath.Join(current, dir[0], dir[1], rel); fsx.IsFile(candidate) && scope.Trusted(current) {
				return candidate, false
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	if own := filepath.Join(scope.Dir(), rel); fsx.IsFile(own) {
		return own, false
	}
	tree, err := p.Tree(cfg)
	if err != nil {
		return "", false
	}
	return filepath.Join(tree.ImpeccableScripts(), payload.Launcher()), true
}

// Check builds a hook command for launcher without downloading the engine, returning *engine.Error if the engine is missing.
func (p *Packs) Check(ctx context.Context, cfg *config.Config, launcher string, ours bool) (*exec.Cmd, error) {
	if !ours {
		cmd := exec.CommandContext(ctx, launcher, "hook")
		cmd.Env = proc.Environ(p.Env(cfg))
		proc.HideWindow(cmd)
		return cmd, nil
	}
	resolver := p.resolver(cfg, filepath.Dir(launcher))
	found, _, err := resolver.Find(ctx)
	if err != nil {
		return nil, err
	}
	return resolver.Command(ctx, found, "hook"), nil
}

// Remember stores the launcher used for a session's edits.
func (p *Packs) Remember(session, launcher string, ours bool) {
	if session == "" || launcher == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.launchers[session] = launched{launcher: launcher, ours: ours}
}

func (p *Packs) Remembered(session string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.launchers[session]
	return l.launcher, l.ours
}

// Forget removes session launcher tracking.
func (p *Packs) Forget(session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.launchers, session)
}

// Count increments the tally for check and outcome.
func (p *Packs) Count(check, outcome string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tallies[[2]string{check, outcome}]++
}

// Tallies returns sorted check execution tallies.
func (p *Packs) Tallies() []Tally {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Tally, 0, len(p.tallies))
	for key, count := range p.tallies {
		out = append(out, Tally{Check: key[0], Outcome: key[1], Count: count})
	}
	slices.SortFunc(out, func(a, b Tally) int {
		return strings.Compare(a.Check+"\x00"+a.Outcome, b.Check+"\x00"+b.Outcome)
	})
	return out
}
