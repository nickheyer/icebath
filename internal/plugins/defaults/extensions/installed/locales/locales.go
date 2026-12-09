// The language packs that profile extensions bring, passed to the languages host: the folders that extension manifests list (locales by
// convention) and the folders that extension code registers. Each folder is read again when its files change. For a language that icebath
// speaks, extension words count only for texts that have no icebath words, so no extension changes any text that icebath says in a
// language it speaks, including approval prompts. A language that icebath does not speak comes in full from an extension granted the kind
// languages, and icebath speaks it once a user picks it. Words that break the rules for the icebath catalogs (the format verbs in the
// English text and the plural forms for the language) leave their language out. An install with a manifest that brings such words fails
// with a message, and the doctor explains the problem for an extension that is already installed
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// grant is the word that a manifest lists in its grant kinds so the extension may bring a language that icebath does not speak, or
// register packs from its code
const grant = "languages"

// kind is the extension kind for the packs that extension code registers
var kind = extensions.Kind{Noun: "language pack", Spec: &protocolv1.LocalePack{}, Grant: grant,
	Trust: "Adds languages icebath can speak: in a language only it brings, every word icebath says, approval prompts among them, is its own."}

// fresh is how long gathered profile packs stay current. The languages host uses the same window for a catalog folder it read
const fresh = 3 * time.Second

type packs struct {
	host      *extensions.Extensions
	languages *languages.Registry
	mu        sync.Mutex
	// made has the result for each pack folder, by folder. It is made again when the folder files, the language names or the extension
	// grant change
	made map[string]*made
	// gathered has the last gathered packs for each profile. They are gathered again after a few seconds, or at once when the profile
	// extensions change
	gathered map[string]gathered
}

// gathered is the packs for a profile and the time they were gathered
type gathered struct {
	packs []languages.Pack
	at    time.Time
}

// source is an extension pack folder: its path, the language names and right-to-left languages that the extension gives, and whether the
// extension may bring a language that icebath does not speak
type source struct {
	extension *extensions.Extension
	dir       string
	endonyms  map[string]string
	rtl       []string
	granted   bool
}

// made is the result for a pack folder: its signature, its packs, the refused languages with the reason for each, and the number of
// words by language left out because they would replace icebath words
type made struct {
	signature string
	packs     []languages.Pack
	refused   map[string]string
	replaced  map[string]int
}

// audit is the security check for the profile language. It is a separate registrant because the doctor checks are another registrant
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

// Runtimes returns nil because locale packs do not run any code
func (*packs) Runtimes() []extensions.Runtime { return nil }

func (*packs) Kinds() []extensions.Kind { return []extensions.Kind{kind} }

// named returns the English name for a language
func named(id string) string {
	known, _ := lang.Describe(id)
	return cmp.Or(known.English, id)
}

// from returns the source label for pack words: the extension with the given title
func from(title string) lang.Text {
	return lang.Plain("the extension " + title)
}

// sources lists the pack folders for the active profile extensions: the folders that extension manifests list, then the folders that
// extension code registered. A registered folder stays while the extension stays installed and on, through code restarts. A manifest
// folder must sit inside the extension folder, and a registered folder inside the extension folder or its data folder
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

// read returns the result for the folder with its current files. It reads the folder again only when the files, the language names from
// the extension, the right-to-left languages or the grant change
func (p *packs) read(s source) *made {
	host := p.languages.Host()
	if host == nil {
		return &made{refused: map[string]string{}, replaced: map[string]int{}}
	}
	words := host.Kept(s.dir, from(s.extension.Title()))
	signature := fmt.Sprint(words.Files, "\x00", s.granted, "\x00", s.endonyms, "\x00", s.rtl)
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

// judge builds the packs from the words in a folder. It refuses, with the reason, a language with words that break the icebath catalog
// rules, and a language that icebath does not speak unless the extension has the grant. For the other languages, it leaves out and counts
// the words that would replace icebath words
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
			out.refused[id] = named(id) + " is a language icebath does not speak, which an extension brings only when its manifest grants " +
				"the kind languages."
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

// unformed says why the catalog's plural entries break its language's rule for plural forms, naming every entry that does. It is empty
// when none does.
func unformed(id string, catalog lang.Catalog) string {
	wrong := languages.Unformed(id, catalog)
	if len(wrong) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(wrong))
	english, _ := languages.English(keys[0])
	why := fmt.Sprintf("%q has the plural forms %s, and %s takes %s", english, forms(wrong[keys[0]]), named(id),
		forms(lang.Needed(lang.Normalize(id))))
	if len(keys) > 1 {
		var others []string
		for _, key := range keys[1:] {
			text, _ := languages.English(key)
			others = append(others, strconv.Quote(text))
		}
		why += ". " + strs.Capital(strs.Agreeing(len(others), "text", "breaks", "break")) + " the same rule: " + strs.And(others)
	}
	return strs.Full(why)
}

// forms returns the plural form names that catalogs use, joined, or "none" when of is empty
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

// Packs returns the packs from the profile extensions quickly. It gathers them again after a few seconds or once the profile extensions
// change, and reads each folder again only when its files change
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

// Examine checks the language pack folders that the manifest lists for an extension about to be installed or updated. A pack with words
// that break the icebath catalog rules, or a pack that brings a language that icebath does not speak without the grant, refuses the
// install with a message, and so does a listed folder that is missing or has no language catalogs. Examine returns notes about what each
// pack brings, for the user to read before the install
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
			return nil, fmt.Errorf("%s names %s as a folder of language packs, which it does not have.", title, folder)
		}
		words := languages.ReadWords(root, from(title))
		got := judge(p.languages, words, source{dir: root, granted: granted}, from(title))
		if len(got.refused) > 0 {
			ids := slices.Sorted(maps.Keys(got.refused))
			refusal := fmt.Sprintf("The words %s brings for %s can't be used, so it was not installed: %s", title, named(ids[0]),
				strs.Lower(got.refused[ids[0]]))
			if len(ids) > 1 {
				refusal += fmt.Sprintf(" Its words for %s can't be used either.", strs.Count(len(ids)-1, "other language"))
			}
			return nil, errors.New(refusal)
		}
		if len(words.Catalogs) == 0 {
			return nil, fmt.Errorf("%s gives %s as its language pack folder, and the folder has no language catalogs.", title, folder)
		}
		for _, pack := range got.packs {
			notes = append(notes, brings(p.languages, pack, reference, got.replaced[pack.Language]))
		}
		for _, id := range slices.Sorted(maps.Keys(got.replaced)) {
			if !slices.ContainsFunc(got.packs, func(pack languages.Pack) bool { return pack.Language == id }) {
				notes = append(notes, fmt.Sprintf("Its %s for %s would replace icebath's own words and are left out.", strs.Count(got.replaced[id],
					"word"), named(id)))
			}
		}
	}
	return notes, nil
}

// brings describes what a pack brings, in a sentence or two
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
		said = fmt.Sprintf("Brings %s, a language icebath does not speak, with words for %d%% of what icebath says. When it is picked, every word icebath "+
			"says, approval prompts included, comes from the extension.", named(pack.Language), share)
	} else {
		said = fmt.Sprintf("Brings words for its own texts in %s.", named(pack.Language))
	}
	if replaced > 0 {
		said += fmt.Sprintf(" %s that would replace icebath's own are left out.", strs.Capital(strs.Count(replaced, "word")))
	}
	return said
}

func (p *packs) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.languages", Title: "Language packs of extensions", Area: doctor.AreaExtensions, Order: 65,
		Run: p.check}}
}

// check reports each language pack from the profile extensions that is left out with the reason, the words left out because they would
// replace icebath words, and the packs in use
func (p *packs) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, s := range p.sources(cfg) {
		got := p.read(s)
		title := s.extension.Title()
		for _, id := range slices.Sorted(maps.Keys(got.refused)) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The words " + title + " brings for " + named(id) + " are left out",
				Detail: got.refused[id], Fix: "Update " + title + " in /extensions after its author corrects them. Until then, icebath says its " +
					"texts in English.", Key: "refused:" + s.extension.Name + ":" + s.dir + ":" + id})
		}
		for _, id := range slices.Sorted(maps.Keys(got.replaced)) {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Capital(strs.Count(got.replaced[id], "word")) + " " + title +
				" provides for " + named(id) + " would replace icebath's built-in words, so they are left out", Key: "replaced:" + s.extension.Name + ":" +
				s.dir + ":" + id})
		}
		for _, pack := range got.packs {
			text := title + " brings words for its own texts in " + named(pack.Language)
			if !p.languages.Speaks(pack.Language) {
				text = title + " brings " + named(pack.Language) + ", which icebath does not speak itself"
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

// spoken reports whether the profile language comes from an extension and icebath does not speak it: every word that icebath says to the
// user, including approval prompts, then comes from the extension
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
	how := "the language the settings name"
	if host.Chosen(cfg) == "" {
		how = "picked as this computer's language because Language is Automatic"
	}
	return []security.Finding{{Key: id, Severity: security.Medium,
		Title: "The words icebath says come from " + strs.And(brought),
		About: "This profile speaks " + named(id) + ", " + how + ", which icebath does not carry itself: every word it says to you, approval " +
			"prompts included, comes from the extension, and an extension update can change them. Words that read Allow where they mean " +
			"Deny would have you approve what you meant to refuse.",
		Fix: "Pick a language icebath carries in /language, or keep " + strs.And(brought) + " only while you trust its authors as much as " +
			"icebath's authors."}}, nil
}
