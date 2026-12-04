// The three design packs icebath carries, the Elephant-Goldfish Model, Hallmark and Impeccable: whether each is on for a profile, the tree
// they are served from, Hallmark's scripts run on icebath's Node, Impeccable's engine and the launchers its checks run, and how often the
// checks ran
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	designconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Names of the packs, the namespaces their skills are served under
const (
	EGM        = "egm"
	Hallmark   = "hallmark"
	Impeccable = "impeccable"
)

// The packs in the order they are listed
var Names = []string{EGM, Hallmark, Impeccable}

// One pack as a user reads of it
type Pack struct {
	Name  string
	Title string
	// What it does, a sentence
	About string
	// Setting that switches it on
	Key string
	// What its project's manifest says of it
	Manifest payload.Manifest
}

// Every pack with what its manifest says, its licence as the project records it, read once
var List = sync.OnceValue(func() []Pack {
	egm, _ := payload.Goldfish()
	hallmark, _ := payload.Hallmark()
	impeccable, _ := payload.Impeccable()
	return []Pack{
		{Name: EGM, Title: "Elephant-Goldfish Model", Key: keys[EGM], Manifest: egm,
			About: "Drafts design documents and reviews them with reviewers that run in fresh subagents."},
		{Name: Hallmark, Title: "Hallmark", Key: keys[Hallmark], Manifest: hallmark,
			About: "Designs new pages that look made by a person, with themes and a lint of its rules."},
		{Name: Impeccable, Title: "Impeccable", Key: keys[Impeccable], Manifest: impeccable,
			About: "Designs, critiques and polishes interfaces, with checks of each page the agent writes."},
	}
})

// Setting that switches each pack on
var keys = map[string]string{EGM: designconfig.EGM, Hallmark: designconfig.Hallmark, Impeccable: designconfig.Impeccable}

// The pack of the name, in any case, false for none
func Find(name string) (Pack, bool) {
	for _, p := range List() {
		if strings.EqualFold(p.Name, strings.TrimSpace(name)) {
			return p, true
		}
	}
	return Pack{}, false
}

// Whether the pack is on for the profile of the settings
func On(cfg *config.Config, name string) bool {
	key, ok := keys[name]
	return ok && cfg.GetBool(key)
}

// Whether a person or the profile's environment switched Impeccable's checks off
func HooksOff(cfg *config.Config) bool {
	return hooksOffEnv(cfg) || !cfg.GetBool(designconfig.ImpeccableHooks)
}

// Whether IMPECCABLE_HOOK_DISABLED in the profile's environment switches Impeccable's checks off, as it does those of its own hooks
func hooksOffEnv(cfg *config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(cfg.Getenv(designconfig.HooksOffEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Variables of the profile's environment that override the settings of the design packs, in sentences
func Overrides(cfg *config.Config) []string {
	var out []string
	if hooksOffEnv(cfg) {
		out = append(out, designconfig.HooksOffEnv+" switches the checks of Impeccable off.")
	}
	if cfg.Getenv(designconfig.EngineEnv) != "" {
		out = append(out, designconfig.EngineEnv+" names the engine of Impeccable.")
	}
	if cfg.Getenv(designconfig.HomeEnv) != "" {
		out = append(out, designconfig.HomeEnv+" names the folder downloads of the engine are kept in.")
	}
	if cfg.Getenv("IMPECCABLE_DOWNLOAD_BASE") != "" {
		out = append(out, "IMPECCABLE_DOWNLOAD_BASE names where the engine is downloaded from.")
	}
	return out
}

// Whether Hallmark's lint runs on what the agent writes in the folder: Hallmark on, and its lint on for every project or for a project
// holding the folder
func LintOn(cfg *config.Config, cwd string) bool {
	if !On(cfg, Hallmark) {
		return false
	}
	if cfg.GetBool(designconfig.HallmarkLint) {
		return true
	}
	return LintProject(cfg, cwd) != ""
}

// The project of the lint's list that holds the folder, empty for none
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

// The checks of the design packs that ran since icebath started, by check and how each went
type Tally struct {
	Check   string
	Outcome string
	Count   int
}

// What each check came to
const (
	// It told the agent what it found
	Found = "found"
	// It found nothing to say
	Clean = "clean"
	// It kept a reply going until its findings are fixed
	Held = "held"
	// It could not run
	Failed = "failed"
)

// Checks the packs run
const (
	ImpeccableEdit = "impeccable_edit"
	ImpeccableStop = "impeccable_stop"
	HallmarkLint   = "hallmark_lint"
)

// What a user calls each check, and each way it went
var (
	CheckTitles = map[string]string{ImpeccableEdit: "Impeccable on writes", ImpeccableStop: "Impeccable before replies end",
		HallmarkLint: "Hallmark lint"}
	OutcomeWords = map[string]string{Found: "found something", Clean: "found nothing", Held: "kept a reply going", Failed: "failed"}
)

// The runs of each check since icebath started in words, such as 3 found something, 10 found nothing, by the check's title
func (p *Packs) Said() map[string]string {
	said := map[string][]string{}
	for _, t := range p.Tallies() {
		said[CheckTitles[t.Check]] = append(said[CheckTitles[t.Check]], strconv.Itoa(t.Count)+" "+OutcomeWords[t.Outcome])
	}
	out := make(map[string]string, len(said))
	for title, parts := range said {
		out[title] = strings.Join(parts, ", ")
	}
	return out
}

// What the plugin shares among its parts
type Packs struct {
	terminal *terminal.Terminal
	packages *packages.Packages
	skills   *skills.Registry
	mu       sync.Mutex
	tallies  map[[2]string]int
	// Launcher of Impeccable each session's edits ran, which the check before its reply ends runs again
	launchers map[string]launched
}

// A launcher a session's edits ran, and whether it is the tree's
type launched struct {
	launcher string
	ours     bool
}

func New(term *terminal.Terminal, pm *packages.Packages, skillset *skills.Registry) *Packs {
	return &Packs{terminal: term, packages: pm, skills: skillset, tallies: map[[2]string]int{}, launchers: map[string]launched{}}
}

// The skills host the packs are served by
func (p *Packs) Skills() *skills.Registry {
	return p.skills
}

// The tree in the folder every profile shares, written when it is not there yet
func (p *Packs) Tree(cfg *config.Config) (*payload.Tree, error) {
	tree, err := payload.Materialize(cfg)
	if err != nil {
		return nil, fmt.Errorf("The files of the design skills could not be written to %s: %w", payload.Folder(cfg), err)
	}
	return tree, nil
}

// Environment the programs of the packs run in: the one the profile's commands get
func (p *Packs) Env(cfg *config.Config) map[string]string {
	if p.terminal == nil {
		return cfg.Environ()
	}
	return p.terminal.ChildEnv(cfg, nil)
}

// What finds and installs Impeccable's engine for the profile, for the scripts of the tree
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

// File of the folder of the trees that lists the engines icebath downloaded, which an uninstall removes
const downloads = "engines.txt"

// Impeccable's engine for the profile, downloaded and checked when none is here and install is asked, a download recorded for the
// uninstall. What the search passed over, and why none can run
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

// Adds a downloaded engine to the list the uninstall reads
func (p *Packs) record(cfg *config.Config, program string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	listed := Downloads(cfg)
	if slices.Contains(listed, program) {
		return
	}
	file := filepath.Join(payload.Folder(cfg), downloads)
	if err := fsx.Write(file, []byte(strings.Join(append(listed, program), "\n")+"\n"), 0o600); err != nil {
		log.Warn().Err(err).Str("file", file).Msg("design skills: the engine downloaded could not be recorded for the uninstall")
	}
}

// Engines icebath downloaded that are still there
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

// One of Hallmark's scripts run on icebath's Node with the arguments, Node installed when it is not there and the profile allows it, or
// a user asked, which explicit says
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
		return nil, errors.New("Hallmark's scripts run on Node, which this icebath can't install.")
	}
	runner, err := p.packages.Ensure(ctx, cfg, packages.Node, packages.Ensuring{Base: p.Env(cfg), Explicit: explicit})
	if err != nil {
		return nil, fmt.Errorf("Hallmark's scripts run on Node, which could not be set up: %w", err)
	}
	return runner.Command(ctx, "node", append([]string{tree.Payload(rel)}, args...)...), nil
}

// Whether Node is installed for Hallmark's scripts, never installing it, and where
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

// Folders of skills a project keeps, where Impeccable's own installer puts the skill
var projectSkills = []string{filepath.Join(".icebath", "skills"), filepath.Join(".agents", "skills")}

// The launcher of Impeccable the checks of a file in the folder run: that of the nearest project above it the profile trusts, otherwise
// that of the profile's own skills, otherwise the tree's, which runs the engine as icebath finds it
func (p *Packs) Launcher(cfg *config.Config, start string) (string, bool) {
	rel := filepath.Join("impeccable", "scripts", payload.Launcher())
	scope := p.skills.Scope(cfg, "")
	current, err := filepath.Abs(start)
	if err != nil {
		current = start
	}
	for current != "" {
		for _, dir := range projectSkills {
			if candidate := filepath.Join(current, dir, rel); fsx.IsFile(candidate) && scope.Trusted(current) {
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

// The command a check of Impeccable runs: a launcher a project or the profile installed run with hook, or the engine of the tree run as
// its launcher would run it, only when it is on this computer already, since a check never downloads it; an *engine.Error when it is not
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

// Remembers the launcher a session's edits ran and whether it is the tree's, and gives them back for its check before a reply ends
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

// Forgets what a session's edits ran, once it is over
func (p *Packs) Forget(session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.launchers, session)
}

// Counts a run of a check and how it went
func (p *Packs) Count(check, outcome string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tallies[[2]string{check, outcome}]++
}

// The runs of the checks since icebath started, sorted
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
