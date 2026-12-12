package prompt

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Tier orders prompt sections from least to most volatile to maximize provider prompt cache prefix reuse.
type Tier int

const (
	// Stable never changes across turns (agent identity and core rules).
	Stable Tier = iota
	// Project covers workspace context and project instructions.
	Project
	// Kept stores persistent state such as memory and skills.
	Kept
	// Turn contains per-message context such as profile, time, and environment.
	Turn
)

// Tiers lists prompt tiers in assembly order.
var Tiers = []Tier{Stable, Project, Kept, Turn}

func (t Tier) String() string {
	switch t {
	case Stable:
		return "stable"
	case Project:
		return "project"
	case Kept:
		return "kept"
	}
	return "turn"
}

// TierNamed parses a tier name, returning false if unrecognized.
func TierNamed(name string) (Tier, bool) {
	for _, tier := range Tiers {
		if tier.String() == name {
			return tier, true
		}
	}
	return 0, false
}

// Changes returns a human-readable update frequency label for the tier.
func (t Tier) Changes() string {
	switch t {
	case Stable:
		return "Never"
	case Project:
		return "Per project"
	case Kept:
		return "Per session"
	}
	return "Per message"
}

// Holds returns a brief description of the tier's contents.
func (t Tier) Holds() string {
	switch t {
	case Stable:
		return "identity and advice"
	case Project:
		return "project files and folder"
	case Kept:
		return "memory and skills"
	}
	return "profile, time and setup"
}

// Surface identifies a client UI or delivery channel that affects prompt formatting.
type Surface struct {
	Name, Title string
}

// Surfaces lists supported prompt surfaces, with the interactive app first.
var Surfaces = []Surface{{"tui", "This app"}, {"cli", "Command line"}, {"cron", "Jobs"}, {"api_server", "API server"}, {"acp", "Code editor"}}

// SurfaceTitle returns the display title for a surface name, or name if unknown.
func SurfaceTitle(name string) string {
	for _, surface := range Surfaces {
		if surface.Name == name {
			return surface.Title
		}
	}
	return name
}

type Section struct {
	Tier Tier
	// Name identifies the section in prompt-size output; unnamed sections count only toward their tier.
	Name string
	Text string
}

// Env provides context for building prompt sections on a turn.
type Env struct {
	// Config is the active profile configuration.
	Config    *config.Config
	SessionID string
	Cwd       string
	Provider  string
	Model     string
	// Tools lists tool names available on this turn.
	Tools []string
	// Kind is the provider spec kind.
	Kind string
	// Platform identifies the target surface (such as "tui" or "cli").
	Platform string
	// Started is when the session started.
	Started time.Time
	// ContextLength is the model context window in tokens, or 0 if unknown.
	ContextLength int
	// Facts stores merged model metadata for the active route, or zero if unknown.
	Facts provider.Facts
	// Conduct tracks the model's tool-use behavior in this session.
	Conduct Conduct
	// Definitions lists tool schemas sent to the model.
	Definitions []map[string]any
	// IgnoreRules disables project instructions, SOUL.md, memory, and preloaded skills.
	IgnoreRules bool
	// Skills lists skill names preloaded for this session.
	Skills []string
	// Focus enables coding focus mode, listing non-coding tools by name only.
	Focus bool
	// Coding overrides coding-session detection when non-nil.
	Coding *bool
	// OneShot indicates a single-query session such as icebath -z.
	OneShot bool
	// Note receives user-facing notices while building the prompt, if non-nil.
	Note func(text string)
	// Flagged reports prompt-injection scan matches; falls back to Note if nil.
	Flagged func(found Found)
	// Keep memoizes generated section text by name across prompt rebuilds.
	Keep func(name string, make func() string) string
	// Scans screens prompt files and project context against declared variable names.
	Scans *Scanner
}

// Conduct summarizes how many model replies exist in the session and how many announced actions without calling tools.
type Conduct struct {
	Replies   int
	Announced int
}

// Narrates reports whether the model has zero replies or previously announced actions without calling tools.
func (c Conduct) Narrates() bool {
	return c.Replies == 0 || c.Announced > 0
}

// Notify sends text to Note if configured.
func (e *Env) Notify(text string) {
	if e.Note != nil {
		e.Note(text)
	}
}

// Flag reports a threat finding with Env's profile and session filled in, falling back to Notify.
func (e *Env) Flag(found Found) {
	if e.Flagged == nil {
		e.Notify(found.Notice())
		return
	}
	if found.Session == "" {
		found.Session = e.SessionID
	}
	if found.Profile == "" && e.Config != nil {
		found.Profile = e.Config.Profile()
	}
	e.Flagged(found)
}

// Kept returns memoized text under name, or calls make if Keep is nil.
func (e *Env) Kept(name string, make func() string) string {
	if e.Keep == nil {
		return make()
	}
	return e.Keep(name, make)
}

// Threats scans text at scope with Env's scanner, falling back to the base scanner when Scans is nil.
func (e *Env) Threats(text string, scope Scope) []string {
	if e == nil {
		return baseScanner.Threats(text, scope)
	}
	return e.Scans.Threats(text, scope)
}

// Offers reports whether tool is in Env.Tools.
func (e *Env) Offers(tool string) bool {
	return slices.Contains(e.Tools, tool)
}

// Takes reports whether tool is offered and accepts argument.
func (e *Env) Takes(tool, argument string) bool {
	for _, definition := range e.Definitions {
		function, _ := definition["function"].(map[string]any)
		if function["name"] != tool {
			continue
		}
		parameters, _ := function["parameters"].(map[string]any)
		properties, _ := parameters["properties"].(map[string]any)
		_, ok := properties[argument]
		return ok
	}
	return false
}

type Registrant interface {
	Sections(ctx context.Context, env *Env) ([]Section, error)
}

// Instructions is implemented by registrants that load project instruction files, adding their filenames to Strict modification checks.
type Instructions interface {
	InstructionFiles() []string
}

// Keyed is implemented by registrants whose sections depend on session state that the rest of Env does not carry, such as the user's
// own computer a session can act on. Their keys join the key a built prompt is stored under, so a change rebuilds the prompt and a
// stored prompt built for another key is never reused.
type Keyed interface {
	Key(env *Env) string
}

// Key joins the keys of every Keyed registrant in registration order, searching nested registries. A nil registry has no key.
func (r *Registry) Key(env *Env) string {
	if r == nil {
		return ""
	}
	var keys []string
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if key := nested.Key(env); key != "" {
				keys = append(keys, key)
			}
			continue
		}
		if keyed, ok := registrant.(Keyed); ok {
			if key := keyed.Key(env); key != "" {
				keys = append(keys, key)
			}
		}
	}
	return strings.Join(keys, "\x00")
}

// Keeper refreshes and previews session system prompts.
type Keeper interface {
	// Refresh marks a session prompt for rebuild on its next turn.
	Refresh(ctx context.Context, cfg *config.Config, session string) error
	// Preview returns the prompt Env and toolset mapping for a new session in directory on platform.
	Preview(ctx context.Context, cfg *config.Config, directory, platform string) (*Env, map[string]string, error)
}

var ErrNoKeeper = errors.New("No prompt builder is registered.")

type Registry struct {
	registrants []Registrant
	// host is the owning Prompt registry, or nil on the root registry.
	host *Prompt
}

func (r *Registry) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok && r.host != nil {
		nested.host = r.host
	}
	r.registrants = append(r.registrants, registrant)
	if r.host != nil {
		r.host.refreshScanner()
	}
}

// Scanner returns the owning Prompt's threat scanner, or the base scanner when unattached.
func (r *Registry) Scanner() *Scanner {
	if r != nil && r.host != nil {
		return r.host.Scanner()
	}
	return baseScanner
}

// Threats scans text at scope using the owning Prompt's threat scanner.
func (r *Registry) Threats(text string, scope Scope) []string {
	return r.Scanner().Threats(text, scope)
}

// stamp fills env.Scans from the owning Prompt when unset.
func (r *Registry) stamp(env *Env) {
	if env != nil && env.Scans == nil {
		env.Scans = r.Scanner()
	}
}

func (r *Registry) Sections(ctx context.Context, env *Env) ([]Section, error) {
	r.stamp(env)
	var sections []Section
	for _, registrant := range r.registrants {
		more, err := registrant.Sections(ctx, env)
		if err != nil {
			return nil, err
		}
		sections = append(sections, more...)
	}
	return sections, nil
}

// Build assembles the full system prompt ordered by tier and registration order.
func (r *Registry) Build(ctx context.Context, env *Env) (string, error) {
	r.stamp(env)
	sections, err := r.Sections(ctx, env)
	if err != nil {
		return "", err
	}
	return Join(sections), nil
}

// Join concatenates non-empty sections ordered by tier.
func Join(sections []Section) string {
	sections = slices.Clone(sections)
	slices.SortStableFunc(sections, func(a, b Section) int { return cmp.Compare(a.Tier, b.Tier) })
	var parts []string
	for _, section := range sections {
		if text := strings.TrimSpace(section.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// Prefix returns the concatenated Stable tier sections.
func Prefix(sections []Section) string {
	return Join(slices.DeleteFunc(slices.Clone(sections), func(section Section) bool { return section.Tier != Stable }))
}

func (r *Registry) Refresh(ctx context.Context, cfg *config.Config, session string) error {
	keeper, ok := r.keeper()
	if !ok {
		return ErrNoKeeper
	}
	return keeper.Refresh(ctx, cfg, session)
}

func (r *Registry) Preview(ctx context.Context, cfg *config.Config, directory, platform string) (*Env, map[string]string, error) {
	keeper, ok := r.keeper()
	if !ok {
		return nil, nil, ErrNoKeeper
	}
	return keeper.Preview(ctx, cfg, directory, platform)
}

// keeper returns the first registered Keeper, searching nested registries.
func (r *Registry) keeper() (Keeper, bool) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if keeper, ok := nested.keeper(); ok {
				return keeper, true
			}
			continue
		}
		if keeper, ok := registrant.(Keeper); ok {
			return keeper, true
		}
	}
	return nil, false
}

type Prompt struct {
	Registry
	// inventories caches session inventories and joins concurrent builds of the same one.
	inventories inventories
	// mu guards names and named while Naming or late Register calls rebuild scanner.
	mu      sync.Mutex
	names   []string
	named   bool
	scanner atomic.Pointer[Scanner]
}

func New() *Prompt {
	p := &Prompt{}
	p.Registry.host = p
	return p
}

// Register attaches a prompt section registrant.
func (p *Prompt) Register(registrant Registrant) {
	p.Registry.Register(registrant)
}

// Naming compiles the threat scanner over the declared credential and setting environment variable names.
func (p *Prompt) Naming(names []string) {
	p.mu.Lock()
	p.names = slices.Clone(names)
	p.named = true
	files := p.instructionFiles()
	p.mu.Unlock()
	p.scanner.Store(newScanner(names, files))
}

// refreshScanner rebuilds the threat scanner when a registrant providing instruction filenames arrives after Naming.
func (p *Prompt) refreshScanner() {
	p.mu.Lock()
	named := p.named
	names := slices.Clone(p.names)
	files := p.instructionFiles()
	p.mu.Unlock()
	if named || len(files) > 0 {
		p.scanner.Store(newScanner(names, files))
	}
}

// instructionFiles collects project instruction filenames declared across all registrants.
func (p *Prompt) instructionFiles() []string {
	var files []string
	for _, registrant := range p.all() {
		if provider, ok := registrant.(Instructions); ok {
			files = append(files, provider.InstructionFiles()...)
		}
	}
	return files
}

// Scanner returns the configured threat scanner, or the base scanner before Naming is called.
func (p *Prompt) Scanner() *Scanner {
	if p != nil {
		if s := p.scanner.Load(); s != nil {
			return s
		}
	}
	return baseScanner
}
