// Bringing in the setup of another agent program, such as Claude Code, Codex or OpenClaw: finding it on this computer, the plan of what of
// it can come and what it would change, the import through the doors of the features that take each thing, the record that sees a source
// change and brings it in again, and the undo. The programs are brought by importer plugins, the things they hold are taken in by the
// features that own them, and the host names none of them
package migrate

import (
	"context"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Where a program keeps its setup on this computer
type Place struct {
	// Folder or file it is read from
	Path string
	// What it is, a phrase: "the folder of Claude Code", "an export in Downloads"
	Label string
}

// A group of things of a source a person takes or leaves as a whole, such as an option of OpenClaw's catalog
type Option struct {
	ID, Title, About string
	// Left unless the person takes it
	Off bool
	// It moves keys, tokens or passwords
	Keys bool
}

// Named set of the options of a source, taken in place of those on by default
type Preset struct {
	Name, Title string
	Options     []string
}

// A value a person may give a source, such as the folder its workspace instructions go to
type Field struct {
	Name, Title, About string
	// It names a folder of this computer
	Folder bool
}

// What putting a program's folder aside did, or would do
type Cleaned struct {
	// Where the folder went, or would go
	To string
	// What the folder held that the program works with, each a phrase, said before it moves
	Held []string
}

// What a source holds at a place, read for a plan
type Setup struct {
	Things []Thing
	// Sentences the plan says above the things, such as bots an export left out
	Notes []string
	// What of the setup has no place here and was left where it is, each a sentence
	Left []string
}

// Another agent program whose setup a profile can take in
type Source struct {
	// How the record and /migrate call it: claude-code, codex, openclaw
	Name, Title string
	// What of its setup comes, a phrase: "settings, memory, skills, MCP servers and sessions"
	About string
	// Places its setup is kept on this computer as the environment of the profile names them, those there alone, the main one first
	Find func(cfg *config.Config) []Place
	// What of the setup at the place can come into a profile, read without changing anything; ask carries the text pasted and the
	// values given
	Read func(ctx context.Context, cfg *config.Config, place Place, ask Ask) (Setup, error)
	// Groups of things a person takes or leaves as a whole, in the order a plan lists them
	Options []Option
	Presets []Preset
	Fields  []Field
	// Processes of the program running now, each a phrase a person reads before an import; nil for a program that keeps none
	Running func(ctx context.Context) []string
	// Puts the program's folder aside at the person's ask, as OpenClaw's cleanup does; nil for a program whose folder stays as it is
	Clean func(ctx context.Context, place Place, dry bool) (Cleaned, error)
	// What the person sends the program so it writes the export this source reads, empty for one whose files are read as they are
	Prompt string
	// It takes a reply pasted, such as the export a bot wrote in a chat
	Pasted bool
}

// Finds the option of the id, false for none
func (s Source) Option(id string) (Option, bool) {
	at := slices.IndexFunc(s.Options, func(o Option) bool { return o.ID == id })
	if at < 0 {
		return Option{}, false
	}
	return s.Options[at], true
}

// How a thing fits the profile it would come into
type State int

const (
	// Nothing of it is here: it comes in
	Fresh State = iota
	// It is here as it is there: nothing to do
	Same
	// Something of its name is here and differs: a conflict the person settles
	Differs
	// It can't come, as Why says
	Refused
)

// How a conflict is settled
type Settle string

const (
	// What the profile holds stays, and the thing does not come
	Keep Settle = "keep"
	// The thing comes over what the profile holds
	Replace Settle = "replace"
	// The thing comes beside what the profile holds, under another name
	Rename Settle = "rename"
	// What the thing adds comes, what the profile holds stays
	Merge Settle = "merge"
)

// What taking a thing in would do to a profile, as the feature that takes it says
type Fit struct {
	State State
	// What taking it in does, a phrase: "Adds the MCP server github"
	Does string
	// What the profile holds of it now, a phrase, for a conflict: "Working folder is ~/work"
	Held string
	// What keeps it from coming, a sentence, for one refused
	Why string
	// Where it lands, as a person reads it
	To string
	// Ways besides keeping what is held a conflict may be settled
	Settles []Settle
	// What the profile holds of it now, summed up, which a later import compares with what it wrote; empty for a kind that only adds
	Digest string
	// Something to know before it comes, a sentence
	Note string
	// Why it comes only when the person takes it themselves, such as risky patterns a scan found in it; empty for one that comes as asked
	Ask string
}

// What landing a thing did
type Did string

const (
	Added    Did = "added"
	Replaced Did = "replaced"
	Renamed  Did = "renamed"
	Merged   Did = "merged"
)

// What an import did with one thing, kept in the record for an undo and a later import
type Landed struct {
	Did Did `json:"did"`
	// What it landed as, such as the key of a setting, the id of a provider or the path of a file; the new name of one renamed
	Name string `json:"name,omitempty"`
	// What the profile held before, for an undo; never a secret
	Before any `json:"before,omitempty"`
	// What it wrote, summed up, which an undo and a later import compare with what is held then
	Digest string `json:"digest,omitempty"`
	// What it added piece by piece, such as entries of memory or the ids of sessions, which an undo takes out again
	Parts []string `json:"parts,omitempty"`
	// What was done, a sentence
	Said string `json:"said"`
}

// A file of the profile as the snapshot taken before the import held it, false when it held none
type Earlier func(rel string) ([]byte, bool)

// A feature that takes in things of one kind through its own door
type Lander struct {
	Kind Kind
	// What taking the thing in would do to the profile of the settings, read without changing anything
	Plan func(ctx context.Context, cfg *config.Config, thing Thing) Fit
	// Takes the thing in, settled as the person said for one that differs
	Land func(ctx context.Context, cfg *config.Config, thing Thing, settle Settle) (Landed, error)
	// Takes back what an import did, leaving what changed since; what it did, a sentence. Earlier reads the profile as it was
	Undo func(ctx context.Context, cfg *config.Config, landed Landed, earlier Earlier) (string, error)
}

type Registrant interface {
	// Programs whose setup the registrant reads
	Sources() []Source
}

// Registrant whose feature takes in things of other agents' setups; one that only lands returns no sources
type Taker interface {
	Takes() []Lander
}

// A registrant of fixed sources
type Sources []Source

func (s Sources) Sources() []Source { return s }

// A registrant of fixed landers, which brings no source
type Landers []Lander

func (Landers) Sources() []Source { return nil }

func (l Landers) Takes() []Lander { return l }

// Registrant whose feature reads variables of the profile's environment no setting names, such as the keys of voices, which a key another
// agent kept may go into
type Reader interface {
	// What of icebath reads the variable, as a person reads it; empty for nothing of the registrant's
	Reads(cfg *config.Config, name string) string
}

// What a feature says of the variables it reads, which brings no source
type Reads func(cfg *config.Config, name string) string

func (Reads) Sources() []Source { return nil }

func (r Reads) Reads(cfg *config.Config, name string) string { return r(cfg, name) }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Migrate
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every source the registrants bring, those of nested registries in their place, the first of a name winning
func (r *Registry) Sources() []Source {
	var out []Source
	for _, registrant := range r.registrants {
		for _, source := range registrant.Sources() {
			if !slices.ContainsFunc(out, func(s Source) bool { return s.Name == source.Name }) {
				out = append(out, source)
			}
		}
	}
	return out
}

// Every lander the registrants bring, those of nested registries in their place, the first of a kind winning
func (r *Registry) Takes() []Lander {
	var out []Lander
	for _, registrant := range r.registrants {
		taker, ok := registrant.(Taker)
		if !ok {
			continue
		}
		for _, lander := range taker.Takes() {
			if !slices.ContainsFunc(out, func(l Lander) bool { return l.Kind == lander.Kind }) {
				out = append(out, lander)
			}
		}
	}
	return out
}

// What of icebath the registrants say reads the variable, those of nested registries in their place; empty for nothing
func (r *Registry) Reads(cfg *config.Config, name string) string {
	for _, registrant := range r.registrants {
		if reader, ok := registrant.(Reader); ok {
			if what := reader.Reads(cfg, name); what != "" {
				return what
			}
		}
	}
	return ""
}

// Hands a plugin the host the registry is nested in
func (r *Registry) Host() *Migrate {
	return r.host
}

// Finds the source of the name, false for none
func (r *Registry) Source(name string) (Source, bool) {
	sources := r.Sources()
	at := slices.IndexFunc(sources, func(s Source) bool { return s.Name == name })
	if at < 0 {
		return Source{}, false
	}
	return sources[at], true
}

// Finds the lander of the kind, false for a kind no feature takes
func (r *Registry) lander(kind Kind) (Lander, bool) {
	landers := r.Takes()
	at := slices.IndexFunc(landers, func(l Lander) bool { return l.Kind == kind })
	if at < 0 {
		return Lander{}, false
	}
	return landers[at], true
}

// The setups of other agent programs every profile can bring in: the sources and the features that take what they hold, the record of
// each profile's imports, the snapshot taken before one and the offer made at a profile's first start
type Migrate struct {
	Registry
	config   *config.Config
	profiles *profile.Profiles
	backup   *backup.Backup

	mu sync.Mutex
	// What tells the person on a profile something once, nil until Telling names it
	tell func(profile, text string)
	// Imports going on in this process, by the record file of their profile, so two never write one record
	busy map[string]bool
}

func New(cfg *config.Config, pr *profile.Profiles, bk *backup.Backup) *Migrate {
	migrateconfig.Register(cfg)
	m := &Migrate{config: cfg, profiles: pr, backup: bk, busy: map[string]bool{}}
	m.Register(Landers{{Kind: File{}.Kind(), Plan: m.planFile, Land: m.landFile, Undo: m.undoFile}})
	return m
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (m *Migrate) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// Has the host tell the person on a profile something once, such as the setups it found at the profile's first start
func (m *Migrate) Telling(tell func(profile, text string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tell = tell
}
