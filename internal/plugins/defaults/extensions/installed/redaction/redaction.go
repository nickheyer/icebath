// Patterns the code of the extensions of the profiles adds to what icebath masks in its logs, debug reports and what leaves this computer,
// handed to the one redaction, which puts them in force after what it masks itself, so an extension only ever has more masked. Each
// profile keeps the patterns of its extensions in a file of its folder, so they are in force from icebath's start on, before the code of
// any extension runs again; they stay while the extension is installed and on, through restarts of its code, and go once it is removed or
// turned off
package redaction

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Word the grants of a manifest name under kinds for its code to add patterns
const grant = "redaction"

// File of a profile's folder that keeps the patterns of its extensions
const keptFile = "redaction.json"

var kind = extensions.Kind{Noun: "redaction pattern", Spec: &protocolv1.RedactionPattern{}, Grant: grant,
	Trust: "Adds to what is masked in logs, debug reports and what leaves this computer: it can hide parts of what icebath writes down, " +
		"never show what icebath masks."}

type patterns struct {
	host      *extensions.Extensions
	redaction *redact.Registry
	config    *config.Config
	// Reads what the profiles kept, the first time it is asked
	reading sync.Once
	mu      sync.Mutex
	// Patterns of the extensions of each profile as last kept, by profile and then by extension
	kept map[string]map[string][]kept
}

// A pattern of an extension as a profile keeps it, with the title of the extension then
type kept struct {
	Key   string `json:"key"`
	Expr  string `json:"expr"`
	Title string `json:"title"`
	From  string `json:"from"`
}

func Register(registry *redact.Registry, cfg *config.Config, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{kind}})
	p := &patterns{host: kinds.Host(), redaction: registry, config: cfg, kept: map[string]map[string][]kept{}}
	registry.Register(p)
	p.host.Listen(p.changed)
}

// Patterns the extensions of every profile add, those each profile kept read the first time; the source of each names the extension and
// its profile, which the most one source may add counts by
func (p *patterns) Patterns() []redact.Pattern {
	p.load()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []redact.Pattern
	for _, name := range slices.Sorted(maps.Keys(p.kept)) {
		byExtension := p.kept[name]
		for _, extension := range slices.Sorted(maps.Keys(byExtension)) {
			for _, k := range byExtension[extension] {
				out = append(out, redact.Pattern{Expr: k.Expr, Title: k.Title, Source: "the extension " + k.From + " of the profile " + name})
			}
		}
	}
	return out
}

// Reads what every profile kept, once, each pattern of an extension the profile no longer has on left out
func (p *patterns) load() {
	p.reading.Do(p.read)
}

// What every profile kept, read
func (p *patterns) read() {
	names, err := profile.Names(p.config)
	if err != nil {
		log.Warn().Err(err).Msg("The profiles could not be listed for the redaction patterns of their extensions")
	}
	for _, name := range names {
		cfg := p.host.Config(name)
		data, err := os.ReadFile(filepath.Join(cfg.ProfileDir(name), keptFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		read := map[string][]kept{}
		if err == nil {
			err = json.Unmarshal(data, &read)
		}
		if err != nil {
			log.Warn().Err(err).Str("profile", name).Msg("The redaction patterns kept of the profile's extensions could not be read")
			continue
		}
		on := map[string]bool{}
		for _, e := range p.host.Active(cfg) {
			on[e.Name] = true
		}
		maps.DeleteFunc(read, func(extension string, _ []kept) bool { return !on[extension] })
		p.mu.Lock()
		if p.kept[name] == nil {
			p.kept[name] = read
		}
		p.mu.Unlock()
	}
}

// What the extensions of the profile that are on add now: the patterns of each whose code registered since it started, or that runs, and
// those kept of one whose code has not run yet, such as just after icebath started
func (p *patterns) gather(cfg *config.Config, before map[string][]kept) map[string][]kept {
	guests := map[string]*extensions.Guest{}
	for _, guest := range p.host.Known(cfg.Profile()) {
		guests[guest.Extension().Name] = guest
	}
	out := map[string][]kept{}
	for _, e := range p.host.Active(cfg) {
		guest := guests[e.Name]
		if guest == nil || !guest.Running() && len(guest.Registrations()) == 0 {
			if earlier := before[e.Name]; len(earlier) > 0 {
				out[e.Name] = earlier
			}
			continue
		}
		var now []kept
		for _, item := range extensions.Specs[protocolv1.RedactionPattern](guest) {
			now = append(now, kept{Key: item.Key, Expr: item.Spec.GetExpr(), Title: item.Spec.GetTitle(), From: e.Title()})
		}
		if len(now) > 0 {
			out[e.Name] = now
		}
	}
	return out
}

// Once the extensions of the profile changed: what they add gathered again, and when it differs from what was kept, kept in the profile's
// folder and put in force
func (p *patterns) changed(name string) {
	p.load()
	cfg := p.host.Config(name)
	p.mu.Lock()
	before := p.kept[name]
	p.mu.Unlock()
	now := p.gather(cfg, before)
	if maps.EqualFunc(before, now, slices.Equal[[]kept]) {
		return
	}
	p.mu.Lock()
	p.kept[name] = now
	p.mu.Unlock()
	file := filepath.Join(cfg.ProfileDir(name), keptFile)
	var err error
	if len(now) == 0 {
		err = os.Remove(file)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var data []byte
		if data, err = json.MarshalIndent(now, "", "  "); err == nil {
			err = fsx.Write(file, data, 0o600)
		}
	}
	if err != nil {
		log.Warn().Err(err).Str("profile", name).Msg("The redaction patterns of the profile's extensions could not be kept for the next start")
	}
	if host := p.redaction.Host(); host != nil {
		host.Refresh()
	}
}
