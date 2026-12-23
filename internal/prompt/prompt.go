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

	"github.com/lotekrelay/icebath/v2/internal/config"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/registry"
)

// Tier orders prompt sections from least to most volatile to maximize provider prompt cache prefix reuse.
type Tier int

const (
	// Identity says who the agent is and never changes across turns. It sorts ahead of Stable, which stays the zero value.
	Identity Tier = iota - 1
	// Stable never changes across turns (icebath's own core rules).
	Stable
	// Project covers workspace context and project instructions.
	Project
	// Kept stores persistent state such as memory and skills.
	Kept
	// Turn contains per-message context such as profile, time, and environment.
	Turn
)

// Tiers lists prompt tiers in assembly order.
var Tiers = []Tier{Identity, Stable, Project, Kept, Turn}

// String returns the tier's name, which is also the name its part of the prompt goes by in settings.
func (t Tier) String() string {
	switch t {
	case Identity:
		return promptconfig.Identity
	case Stable:
		return promptconfig.Stable
	case Project:
		return promptconfig.Project
	case Kept:
		return promptconfig.Kept
	}
	return promptconfig.Turn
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
	case Identity, Stable:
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
	return promptconfig.Holds(t.String())
}

// Surface is a surface a session prompt can be built for, with the title a client lists it under when it offers a preview of the
// prompt.
type Surface struct {
	Name, Title string
}

// Surfaces returns the surfaces a session a client or a program starts can run on, each of which can change the prompt through its
// formatting guidance or its toolsets: first a client of no stated kind, the surface of a session whose maker names none, then the
// client kinds in the order a client declares them, then the other callers icebath knows by name.
func Surfaces() []Surface {
	return []Surface{{surfaces.Local, "Other clients"}, {surfaces.Desktop, "Desktop apps"}, {surfaces.Webapp, "Web clients"},
		{surfaces.TUI, "Terminal clients"}, {surfaces.Mobile, "Mobile apps"}, {surfaces.CLI, "Command-line clients"},
		{surfaces.ACP, "Code editors"}, {surfaces.APIServer, "API server"}, {surfaces.MCP, "MCP clients"}, {surfaces.Cron, "Jobs"}}
}

// Section is one part of a system prompt, with the tier it is assembled in.
type Section struct {
	Tier Tier
	// Name identifies the section in prompt-size output. Unnamed sections count only toward their tier.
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
	// Platform is the surface the session runs on, such as "local", "tui" or the name of a chat app.
	Platform string
	// Started is when the session started.
	Started time.Time
	// ContextLength is the model context window in tokens, or 0 if unknown.
	ContextLength int
	// Facts stores merged model metadata for the active route, or zero if unknown.
	Facts provider.Facts
	// Unsent lists the tiers the session's provider does not receive. Every tier is still built: the session keeps its whole prompt,
	// and the unsent tiers are left out as it is sent and as it is sized.
	Unsent []Tier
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
	// OneShot indicates a single-query session, such as the single question of a command-line client.
	OneShot bool
	// Note receives user-facing notices while building the prompt, if non-nil.
	Note func(text string)
	// Flagged reports prompt-injection scan matches. Flag falls back to Note when it is nil.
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

// Registrant adds sections to the system prompt of a turn.
type Registrant interface {
	Sections(ctx context.Context, env *Env) ([]Section, error)
}

// Instructions is implemented by registrants that load project instruction files, adding their filenames to Strict modification checks.
type Instructions interface {
	InstructionFiles() []string
}

// Keyed is implemented by registrants with sections that depend on session state outside the rest of Env, such as the user's own
// computer a session can act on. Their keys join the key a built prompt is stored under, so a change rebuilds the prompt and a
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
	for _, registrant := range r.registrants.All() {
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

// ErrNoKeeper is returned when no registrant builds and keeps session prompts.
var ErrNoKeeper = errors.New("No prompt builder is registered.")

// Registry holds the registrants that build the system prompt, in registration order.
type Registry struct {
	registrants registry.List[Registrant]
	// host is the Prompt owning the registry, set on the Prompt's own registry and every registry nested in it, or nil when unattached
	host atomic.Pointer[Prompt]
}

// Register appends registrant. A nested registry joins this registry's Prompt along with every registry nested in it. When registrant
// is a registry or can declare instruction files, the Prompt's threat scanner reads its inputs again on its next scan.
func (r *Registry) Register(registrant Registrant) {
	host := r.host.Load()
	nested, ok := registrant.(*Registry)
	if ok && host != nil {
		nested.join(host)
	}
	r.registrants.Register(registrant)
	if _, declares := registrant.(Instructions); host != nil && (ok || declares) {
		host.changes.Add(1)
	}
}

// join attaches r and every registry nested in it to host.
func (r *Registry) join(host *Prompt) {
	r.host.Store(host)
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			nested.join(host)
		}
	}
}

// Scanner returns the owning Prompt's threat scanner, or the base scanner when unattached.
func (r *Registry) Scanner() *Scanner {
	if r != nil {
		if host := r.host.Load(); host != nil {
			return host.Scanner()
		}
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

// Sections returns the sections of every registrant for env, in registration order.
func (r *Registry) Sections(ctx context.Context, env *Env) ([]Section, error) {
	r.stamp(env)
	var sections []Section
	for _, registrant := range r.registrants.All() {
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
	return strings.Join(parts, separator)
}

// Static lists the tiers that never change across turns, in assembly order. Their text is a prompt's static prefix.
var Static = []Tier{Identity, Stable}

// Prefix returns the concatenated sections of the static tiers.
func Prefix(sections []Section) string {
	return Join(slices.DeleteFunc(slices.Clone(sections), func(section Section) bool { return !slices.Contains(Static, section.Tier) }))
}

// Refresh marks a session prompt for rebuild on its next turn through the registered Keeper.
func (r *Registry) Refresh(ctx context.Context, cfg *config.Config, session string) error {
	keeper, ok := r.keeper()
	if !ok {
		return ErrNoKeeper
	}
	return keeper.Refresh(ctx, cfg, session)
}

// Preview returns the prompt Env and toolset mapping for a new session in directory on platform through the registered Keeper.
func (r *Registry) Preview(ctx context.Context, cfg *config.Config, directory, platform string) (*Env, map[string]string, error) {
	keeper, ok := r.keeper()
	if !ok {
		return nil, nil, ErrNoKeeper
	}
	return keeper.Preview(ctx, cfg, directory, platform)
}

// keeper returns the first registered Keeper, searching nested registries.
func (r *Registry) keeper() (Keeper, bool) {
	for _, registrant := range r.registrants.All() {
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

// Prompt is the prompt host: the registry of prompt registrants, the session inventories and the threat scanner.
type Prompt struct {
	Registry
	// inventories caches session inventories and joins concurrent builds of the same one
	inventories inventories
	// scanner screens for the names passed to Naming and the instruction files declared by registrants
	scanner Scanner
	// mu guards names
	mu sync.Mutex
	// names reads the declared variable names, nil before Naming
	names func() []string
	// changes counts each Naming call and each registration that can change the scanner's names or instruction files
	changes atomic.Uint64
}

// New returns an empty prompt host.
func New() *Prompt {
	p := &Prompt{}
	p.Registry.host.Store(p)
	p.scanner.host = p
	return p
}

// Register attaches a prompt section registrant.
func (p *Prompt) Register(registrant Registrant) {
	p.Registry.Register(registrant)
}

// Naming records how to read the declared credential and setting environment variable names, so the threat scanner flags commands that
// unset them. The scanner reads the names and compiles for them on its next scan, never here.
func (p *Prompt) Naming(names func() []string) {
	p.mu.Lock()
	p.names = names
	p.mu.Unlock()
	p.changes.Add(1)
}

// inputs returns the names passed to Naming and the project instruction filenames declared across all registrants.
func (p *Prompt) inputs() (names, files []string) {
	p.mu.Lock()
	declared := p.names
	p.mu.Unlock()
	if declared != nil {
		names = declared()
	}
	for _, registrant := range p.all() {
		if declares, ok := registrant.(Instructions); ok {
			files = append(files, declares.InstructionFiles()...)
		}
	}
	return names, files
}

// Scanner returns the Prompt's threat scanner, which follows the names passed to Naming and the instruction files declared by
// registrants, or the base scanner on a nil Prompt.
func (p *Prompt) Scanner() *Scanner {
	if p == nil {
		return baseScanner
	}
	return &p.scanner
}
