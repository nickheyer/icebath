package prompt

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Part of the system prompt a section goes in. Parts are joined in this order, what changes least first, so a provider's prompt cache keeps
// the longest prefix from turn to turn
type Tier int

const (
	// Same on every turn of every session: who the agent is and how it works
	Stable Tier = iota
	// Of the session's working directory: project instructions, the workspace
	Project
	// What the agent keeps across sessions and changes as it works: memory, skills
	Kept
	// Of the moment the prompt is built: the profile, the time, where the tools run
	Turn
)

// Tiers in the order they are joined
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

// Tier of its name, false for none
func TierNamed(name string) (Tier, bool) {
	for _, tier := range Tiers {
		if tier.String() == name {
			return tier, true
		}
	}
	return 0, false
}

// How often the part changes, as a user reads it beside the heading Changes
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

// What the part holds, in a few words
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

// Where a session may be shown, which changes what its prompt says of how replies show and files reach the user
type Surface struct {
	Name, Title string
}

// Surfaces a prompt is built for, this app first
var Surfaces = []Surface{{"tui", "This app"}, {"cli", "Command line"}, {"cron", "Jobs"}, {"api_server", "API server"}, {"acp", "Code editor"}}

// Title of the surface of the name, the name itself for one not listed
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
	// What the section is, such as "identity" or "context files", which prompt-size lists it by. A section without one is counted in its
	// tier alone
	Name string
	Text string
}

// What the sections of one turn are made for
type Env struct {
	// Settings of the profile the session runs on
	Config    *config.Config
	SessionID string
	Cwd       string
	Provider  string
	Model     string
	// Names of the tools offered on the turn
	Tools []string
	// Kind of the provider, by the name of its spec
	Kind string
	// Where the session is shown, such as "tui" or "cli": the surface whose hints the prompt carries
	Platform string
	// When the session started
	Started time.Time
	// Tokens the model takes in at once, 0 when not known
	ContextLength int
	// Facts holds everything known about the session's model on its route, merged by the models host. It is the zero value when nothing
	// is known
	Facts provider.Facts
	// Conduct is what the session's own record shows of how the model has worked with its tools
	Conduct Conduct
	// Tools offered on the turn as the model is sent them
	Definitions []map[string]any
	// The user asked for no project instructions, SOUL.md, memory or preloaded skills
	IgnoreRules bool
	// Skills the session was started with, such as by icebath -s, loaded into its prompt
	Skills []string
	// The session works in a code project with the coding focus posture on, so what lies outside coding is offered by name only
	Focus bool
	// Whether the session works on code, as the coding posture decides, when what builds the prompt found that out already for its folder
	// and surface. nil leaves the sections to find it out
	Coding *bool
	// The session answers one query and ends, such as icebath -z
	OneShot bool
	// Tells the user something about the prompt being built, such as a file cut to fit. nil when nobody is told
	Note func(text string)
	// Reports a finding of the scanner in text the prompt was to carry to the hearers of the host, which tell the session. nil leaves the
	// finding to Note as its notice
	Flagged func(found Found)
	// Text the session keeps under the name from the first time it is made, so a prompt built again says it the same way. nil makes it
	// each time
	Keep func(name string, make func() string) string
}

// Conduct is what a session's own record shows of how its model has worked with its tools: how many of the model's replies the session
// has, and how many of those announced an action without making the tool call. Those are the replies the agent sent back to work because
// they only promised work, ended on a step they announced or had a plan only in their reasoning.
type Conduct struct {
	Replies   int
	Announced int
}

// Narrates reports whether the model may answer with an action it announces rather than makes: when the record shows it did, and when the
// record has no reply from the model yet.
func (c Conduct) Narrates() bool {
	return c.Replies == 0 || c.Announced > 0
}

// Tells the user, when someone is told
func (e *Env) Notify(text string) {
	if e.Note != nil {
		e.Note(text)
	}
}

// Reports a finding of the scanner in text the prompt was to carry, the profile and session of the env filled in. Its notice told as Note
// tells where nothing reports findings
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

// Text the session keeps under the name, made the first time
func (e *Env) Kept(name string, make func() string) string {
	if e.Keep == nil {
		return make()
	}
	return e.Keep(name, make)
}

// Whether the tool is offered
func (e *Env) Offers(tool string) bool {
	return slices.Contains(e.Tools, tool)
}

// Whether the tool is offered and takes the argument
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

// What keeps the system prompts of sessions, the agent: told to build them again, and asked what a new session would be sent. A registrant
// that keeps them says so by having these too
type Keeper interface {
	// Builds the prompt the session of the profile of the settings holds again on its next turn
	Refresh(ctx context.Context, cfg *config.Config, session string) error
	// What a new session of the profile of the settings in the directory, shown on the platform, would be sent: what its prompt is built
	// for, and the toolset of each of its tools by name
	Preview(ctx context.Context, cfg *config.Config, directory, platform string) (*Env, map[string]string, error)
}

var ErrNoKeeper = errors.New("Nothing builds system prompts here.")

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Prompt
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Sections(ctx context.Context, env *Env) ([]Section, error) {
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

// System prompt of the turn: every section tier by tier, in the order registered within a tier
func (r *Registry) Build(ctx context.Context, env *Env) (string, error) {
	sections, err := r.Sections(ctx, env)
	if err != nil {
		return "", err
	}
	return Join(sections), nil
}

// Sections tier by tier, in their order within a tier, without the blank ones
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

// Start of the prompt the sections join into that stays the same from session to session: its stable tier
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

// First registrant that keeps prompts, looked for in nested registries too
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
}

func New() *Prompt {
	p := &Prompt{}
	p.Registry.host = p
	return p
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (p *Prompt) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}
