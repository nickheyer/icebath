// Package locales loads locale packs from profile extensions into the languages registry, rejecting invalid catalogs or ungranted languages.
package locales

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/feature/plural"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// grant is the permission required to add new languages or register locale packs from extension code.
const grant = "languages"

// kind identifies the LocalePack extension spec.
var kind = extensions.Kind{Noun: "language pack", Spec: &protocolv1.LocalePack{}, Grant: grant,
	Trust: "Adds languages icebath can speak, supplying all of icebath's messages including approval prompts for added languages."}

// fresh is the cache duration for gathered profile locale packs.
const fresh = 3 * time.Second

type packs struct {
	host      *extensions.Extensions
	languages *languages.Registry
	mu        sync.Mutex
	// made caches validation and pack results keyed by directory.
	made map[string]*made
	// gathered caches profile locale packs keyed by profile name.
	gathered map[string]gathered
}

// gathered stores cached profile packs and the timestamp when they were collected.
type gathered struct {
	packs []languages.Pack
	at    time.Time
}

// source describes a locale pack directory declared by an extension manifest or code.
type source struct {
	extension *extensions.Extension
	dir       string
	endonyms  map[string]string
	rtl       []string
	granted   bool
}

// made caches parsed packs, rejected languages, and filtered override counts for a directory.
type made struct {
	signature string
	packs     []languages.Pack
	refused   map[string]string
	replaced  map[string]int
}

// audit implements security checks for extension-provided profile languages.
type audit struct {
	packs *packs
}

func Register(registry *languages.Registry, kinds *extensions.Registry, checks *doctor.Registry, audits *security.Registry) {
	p := &packs{host: kinds.Host(), languages: registry, made: map[string]*made{}, gathered: map[string]gathered{}}
	kinds.Register(p)
	registry.Register(p)
	checks.Register(p)
	audits.Register(audit{packs: p})
	p.host.Listen(func(profile string) {
		p.mu.Lock()
		delete(p.gathered, profile)
		p.mu.Unlock()
	})
}

// Runtimes returns nil because locale packs do not run code.
func (*packs) Runtimes() []extensions.Runtime { return nil }

func (*packs) Kinds() []extensions.Kind { return []extensions.Kind{kind} }

// named returns the English name for a language ID.
func named(id string) string {
	known, _ := lang.Describe(id)
	return cmp.Or(known.English, id)
}

// from formats the source label for an extension.
func from(title string) lang.Text {
	return lang.Plain(title + " extension")
}

// sources lists valid locale pack directories from active extensions (manifests first, then registered specs).
func (p *packs) sources(cfg *config.Config) []source {
	registered := map[string][]extensions.Item[*protocolv1.LocalePack]{}
	for _, guest := range p.host.Known(cfg.Profile()) {
		registered[guest.Extension().Name] = extensions.Specs[protocolv1.LocalePack](guest)
	}
	var out []source
	for _, e := range p.host.Active(cfg) {
		if e.Manifest == nil {
			continue
		}
		granted := slices.Contains(e.Manifest.Grants.Kinds, grant)
		seen := map[string]bool{}
		for _, dir := range e.Manifest.Locales {
			root := filepath.Join(e.Dir, filepath.FromSlash(strings.Trim(dir, "/")))
			if !seen[root] && fsx.Below(root, e.Dir) {
				seen[root] = true
				out = append(out, source{extension: e, dir: root, granted: granted})
			}
		}
		data := extensions.DataFolder(cfg, e.Name)
		for _, item := range registered[e.Name] {
			given := filepath.FromSlash(strings.TrimSpace(item.Spec.GetDir()))
			root := filepath.Join(e.Dir, given)
			if filepath.IsAbs(given) {
				root = filepath.Clean(given)
			}
			if seen[root] || !fsx.Below(root, e.Dir) && !fsx.Below(root, data) {
				continue
			}
			seen[root] = true
			out = append(out, source{extension: e, dir: root, endonyms: item.Spec.GetEndonyms(), rtl: item.Spec.GetRtl(),
				granted: e.Brings(kind)})
		}
	}
	return out
}

// read loads and validates locale packs from a source directory, caching by file and metadata signature.
func (p *packs) read(s source) *made {
	host := p.languages.Host()
	if host == nil {
		return &made{refused: map[string]string{}, replaced: map[string]int{}}
	}
	words := host.Kept(s.dir, from(s.extension.Title()))
	signature := fmt.Sprint(words.Files, "\x00", s.granted, "\x00", s.endonyms, "\x00", s.rtl, "\x00", p.languages.Stamp())
	p.mu.Lock()
	kept := p.made[s.dir]
	p.mu.Unlock()
	if kept != nil && kept.signature == signature {
		return kept
	}
	out := judge(p.languages, words, s, from(s.extension.Title()))
	out.signature = signature
	p.mu.Lock()
	p.made[s.dir] = out
	p.mu.Unlock()
	return out
}

// judge validates catalogs in words, rejecting invalid plural forms or ungranted languages and dropping overrides of built-in strings.
func judge(registry *languages.Registry, words languages.Words, s source, where lang.Text) *made {
	out := &made{refused: map[string]string{}, replaced: map[string]int{}}
	for _, problem := range words.Problems {
		if _, told := out.refused[problem.Language]; !told {
			out.refused[problem.Language] = strs.Full(problem.Where.String() + ": " + strs.Lower(problem.Text.String()))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(words.Catalogs)) {
		catalog := words.Catalogs[id]
		if _, bad := out.refused[id]; bad {
			continue
		}
		if why := unformed(id, catalog); why != "" {
			out.refused[id] = why
			continue
		}
		if !registry.Speaks(id) && !s.granted {
			out.refused[id] = named(id) + " is not a built-in icebath language. An extension can only add it with the languages grant."
			continue
		}
		kept := lang.Catalog{}
		for key, entry := range catalog {
			if registry.Replaces(id, key) {
				out.replaced[id]++
				continue
			}
			kept[key] = entry
		}
		if len(kept) == 0 {
			continue
		}
		pack := languages.Pack{Language: id, Endonym: strings.TrimSpace(s.endonyms[id]), RTL: slices.Contains(s.rtl, id), Source: where,
			Catalog: kept}
		pack.Version = fmt.Sprint(words.Files, "\x00", pack.Endonym, "\x00", pack.RTL)
		out.packs = append(out.packs, pack)
	}
	return out
}

// unformed returns an error describing catalog entries with invalid plural forms for language id, or "" if valid.
func unformed(id string, catalog lang.Catalog) string {
	wrong := languages.Unformed(id, catalog)
	if len(wrong) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(wrong))
	english, _ := languages.English(keys[0])
	why := fmt.Sprintf("%q provides plural forms %s, but %s requires %s", english, forms(wrong[keys[0]]), named(id),
		forms(lang.Needed(lang.Normalize(id))))
	if len(keys) > 1 {
		var others []string
		for _, key := range keys[1:] {
			text, _ := languages.English(key)
			others = append(others, strconv.Quote(text))
		}
		why += ". " + strs.Capital(strs.Agreeing(len(others), "string", "breaks", "break")) + " the same rule: " + strs.And(others)
	}
	return strs.Full(why)
}

// forms joins plural form names, or returns "none" if empty.
func forms(of []plural.Form) string {
	var names []string
	for _, form := range of {
		names = append(names, lang.FormName(form))
	}
	if len(names) == 0 {
		return "none"
	}
	return strs.And(names)
}

// Packs returns cached or freshly gathered locale packs for cfg.
func (p *packs) Packs(cfg *config.Config) []languages.Pack {
	profile := cfg.Profile()
	p.mu.Lock()
	kept, ok := p.gathered[profile]
	p.mu.Unlock()
	if ok && time.Since(kept.at) < fresh {
		return slices.Clone(kept.packs)
	}
	var out []languages.Pack
	for _, s := range p.sources(cfg) {
		out = append(out, p.read(s).packs...)
	}
	p.mu.Lock()
	p.gathered[profile] = gathered{packs: out, at: time.Now()}
	p.mu.Unlock()
	return slices.Clone(out)
}

// Examine validates manifest locale directories before installing or updating an extension, returning summary notes.
func (p *packs) Examine(cfg *config.Config, manifest *extensions.Manifest, dir string) ([]string, error) {
	if len(manifest.Locales) == 0 {
		return nil, nil
	}
	title := cmp.Or(strings.TrimSpace(manifest.Title), manifest.Name)
	granted := slices.Contains(manifest.Grants.Kinds, grant)
	var reference map[string]bool
	if host := p.languages.Host(); host != nil {
		reference = host.Reference(cfg)
	}
	var notes []string
	for _, folder := range manifest.Locales {
		root := filepath.Join(dir, filepath.FromSlash(strings.Trim(folder, "/")))
		if !fsx.IsDir(root) {
			return nil, fmt.Errorf("%s lists locale directory %s, which does not exist.", title, folder)
		}
		words := languages.ReadWords(root, from(title))
		got := judge(p.languages, words, source{dir: root, granted: granted}, from(title))
		if len(got.refused) > 0 {
			ids := slices.Sorted(maps.Keys(got.refused))
			refusal := fmt.Sprintf("Translations from %s for %s are invalid, so installation was aborted: %s", title, named(ids[0]),
				strs.Lower(got.refused[ids[0]]))
			if len(ids) > 1 {
				refusal += fmt.Sprintf(" Translations for %s are also invalid.", strs.Count(len(ids)-1, "other language"))
			}
			return nil, errors.New(refusal)
		}
		if len(words.Catalogs) == 0 {
			return nil, fmt.Errorf("%s lists locale directory %s, which contains no language catalogs.", title, folder)
		}
		for _, pack := range got.packs {
			notes = append(notes, brings(p.languages, pack, reference, got.replaced[pack.Language]))
		}
		for _, id := range slices.Sorted(maps.Keys(got.replaced)) {
			if !slices.ContainsFunc(got.packs, func(pack languages.Pack) bool { return pack.Language == id }) {
				notes = append(notes, fmt.Sprintf("Skipped %s for %s that would override built-in strings.", strs.Count(got.replaced[id],
					"string"), named(id)))
			}
		}
	}
	return notes, nil
}

// brings formats a summary sentence describing a locale pack.
func brings(registry *languages.Registry, pack languages.Pack, reference map[string]bool, replaced int) string {
	var said string
	if !registry.Speaks(pack.Language) {
		covered := 0
		for key := range pack.Catalog {
			if reference[key] {
				covered++
			}
		}
		share := 0
		if len(reference) > 0 {
			share = 100 * covered / len(reference)
		}
		said = fmt.Sprintf("Adds %s (not built into icebath), covering %d%% of icebath strings. When selected, all of icebath's "+
			"messages including approval prompts come from this extension.", named(pack.Language), share)
	} else {
		said = fmt.Sprintf("Adds translations for extension text in %s.", named(pack.Language))
	}
	if replaced > 0 {
		said += fmt.Sprintf(" Skipped %s that would override built-in strings.", strs.Count(replaced, "string"))
	}
	return said
}

func (p *packs) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.languages", Title: "Language packs of extensions", Area: doctor.AreaExtensions, Order: 65,
		Run: p.check}}
}

// check reports rejected extension locale packs, skipped overrides, and active packs.
func (p *packs) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, s := range p.sources(cfg) {
		got := p.read(s)
		title := s.extension.Title()
		for _, id := range slices.Sorted(maps.Keys(got.refused)) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Translations from " + title + " for " + named(id) + " were skipped",
				Detail: got.refused[id], Fix: "Update " + title + " with /extensions update " + s.extension.Name + " once its author fixes " +
					"them. Until then, icebath falls back to English.",
				Key: "refused:" + s.extension.Name + ":" + s.dir + ":" + id})
		}
		for _, id := range slices.Sorted(maps.Keys(got.replaced)) {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Skipped " + strs.Count(got.replaced[id], "string") + " from " + title +
				" for " + named(id) + " that would override built-in strings", Key: "replaced:" + s.extension.Name + ":" +
				s.dir + ":" + id})
		}
		for _, pack := range got.packs {
			text := title + " provides translations for its own text in " + named(pack.Language)
			if !p.languages.Speaks(pack.Language) {
				text = title + " adds support for " + named(pack.Language) + " (not built into icebath)"
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: text, Key: "pack:" + s.extension.Name + ":" + s.dir + ":" +
				pack.Language})
		}
	}
	return out, nil
}

func (a audit) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "extensions.language", Title: "Words from extensions", Run: a.spoken}}
}

// spoken warns when the active profile language is supplied entirely by an extension.
func (a audit) spoken(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := a.packs.languages.Host()
	if host == nil {
		return nil, nil
	}
	id := host.For(cfg).ID()
	if host.Speaks(id) {
		return nil, nil
	}
	var brought []string
	for _, s := range a.packs.sources(cfg) {
		for _, pack := range a.packs.read(s).packs {
			if slices.Contains(lang.Fallbacks(id), pack.Language) && !slices.Contains(brought, s.extension.Title()) {
				brought = append(brought, s.extension.Title())
			}
		}
	}
	if len(brought) == 0 {
		return nil, nil
	}
	how := "configured in settings"
	if host.Chosen(cfg) == "" {
		how = "selected from the system locale because Language is Automatic"
	}
	return []security.Finding{{Key: id, Severity: security.Medium,
		Title: "icebath's messages come from " + strs.And(brought),
		About: "This profile uses " + named(id) + " (" + how + "), which is not built into icebath. All of icebath's messages including " +
			"approval prompts come from the extension and can change on updates, potentially mislabeling Allow/Deny prompts.",
		Fix: "Choose a built-in language in /language, or keep " + strs.And(brought) + " only if you fully trust its authors."}}, nil
}
