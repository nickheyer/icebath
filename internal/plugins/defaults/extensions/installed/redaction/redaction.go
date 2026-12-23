// Package redaction applies extension-defined redaction patterns to icebath logs, debug reports, and outbound payloads.
// Patterns are persisted per profile so they take effect at startup before extensions launch, and are removed when the extension is disabled or uninstalled.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// grant is the manifest capability name required to register redaction patterns.
const grant = "redaction"

// keptFile is the per-profile cache filename for persisted extension redaction patterns.
const keptFile = "redaction.json"

var kind = extensions.Kind{Noun: "redaction pattern", Spec: &protocolv1.RedactionPattern{}, Grant: grant,
	Trust: "Adds redaction patterns for logs, debug reports, and outbound payloads. It can mask additional text, not unmask existing rules."}

type patterns struct {
	host      *extensions.Extensions
	redaction *redact.Registry
	config    *config.Config
	// reading ensures persisted profile patterns are loaded once on demand.
	reading sync.Once
	mu      sync.Mutex
	// kept stores persisted redaction patterns indexed by profile and extension name.
	kept map[string]map[string][]kept
}

// kept represents a persisted redaction pattern entry.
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

// Patterns returns all active extension redaction patterns across all profiles.
func (p *patterns) Patterns() []redact.Pattern {
	p.load()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []redact.Pattern
	for _, name := range slices.Sorted(maps.Keys(p.kept)) {
		byExtension := p.kept[name]
		for _, extension := range slices.Sorted(maps.Keys(byExtension)) {
			for _, k := range byExtension[extension] {
				out = append(out, redact.Pattern{Expr: k.Expr, Title: k.Title, Source: "extension " + k.From + " in profile " + name})
			}
		}
	}
	return out
}

// load initializes persisted patterns from disk once.
func (p *patterns) load() {
	p.reading.Do(p.read)
}

// read loads persisted extension redaction patterns for each profile, skipping disabled extensions.
func (p *patterns) read() {
	names, err := profile.Names(p.config)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profiles while loading extension redaction patterns")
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
			log.Warn().Err(err).Str("profile", name).Msg("Failed to read extension redaction patterns for profile")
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

// gather collects active patterns for a profile, preserving cached entries for extensions that have not started yet.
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

// changed refreshes a profile's redaction patterns when extensions change, persisting updates and triggering a redaction refresh. The
// masker settles first: its first refresh reads the persisted patterns through Patterns, so by the time the read here begins a line it
// logs is never the first use of the masker, which would come back into the read it is still inside.
func (p *patterns) changed(name string) {
	host := p.redaction.Host()
	if host != nil {
		host.Settle()
	}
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
		log.Warn().Err(err).Str("profile", name).Msg("Failed to save extension redaction patterns")
	}
	if host != nil {
		host.Refresh()
	}
}
