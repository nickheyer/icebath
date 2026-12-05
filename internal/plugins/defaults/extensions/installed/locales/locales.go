// Language packs the extensions of a profile bring, handed to the languages host: the folders their manifests name, locales by convention,
// and those their code registers, each read again once its files change. Words for a language icebath speaks are taken for texts icebath
// carries none for alone, so no extension changes what icebath says, its approval prompts among it, in a language it speaks. A language
// icebath does not speak is taken whole from an extension granted the kind languages, and spoken once a user picks it. Words that break
// the rules icebath's own catalogs keep, the placeholders of their English and the plural forms of their language, leave their language
// out: an install whose manifest brings such words is refused in words, and the doctor says why of an extension already installed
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

// Word the grants of a manifest name under kinds for the extension to bring a language icebath does not speak, or packs from its code
const grant = "languages"

// Kind of the packs the code of an extension registers
var kind = extensions.Kind{Noun: "language pack", Spec: &protocolv1.LocalePack{}, Grant: grant,
	Trust: "Adds languages icebath can speak: in a language only it brings, every word icebath says, approval prompts among them, is its own."}

// How long the packs of a profile are taken as gathered, as the languages host takes a folder of catalogs as read
const fresh = 3 * time.Second

type packs struct {
	host      *extensions.Extensions
	languages *languages.Registry
	mu        sync.Mutex
	// What each folder of packs gave, by folder, made again once its files, its names or the extension's grant changed
	made map[string]*made
	// Packs of each profile as last gathered, gathered again after a few seconds or at once when its extensions changed
	gathered map[string]gathered
}

// Packs of a profile and when they were gathered
type gathered struct {
	packs []languages.Pack
	at    time.Time
}

// A folder of packs of an extension: where it is, what the extension says of its languages, and whether it may bring a language icebath
// does not speak
type source struct {
	extension *extensions.Extension
	dir       string
	endonyms  map[string]string
	rtl       []string
	granted   bool
}

// What a folder of packs gave: its packs, and by language those left out and why, and how many words were left out as they would take
// the place of icebath's own
type made struct {
	signature string
	packs     []languages.Pack
	refused   map[string]string
	replaced  map[string]int
}

// The security check of the language the profile speaks, a registrant of its own as the doctor's checks are another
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

// Name of a language as English calls it
func named(id string) string {
	known, _ := lang.Describe(id)
	return cmp.Or(known.English, id)
}

// The extension as the words of a pack name where they come from
func from(title string) lang.Text {
	return lang.Plain("the extension " + title)
}

// Folders of packs of the extensions of the profile that are on: those their manifests name, then those their code registered, kept
// while the extension stays installed and on through restarts of its code. A folder outside the extension's own and its data folder
// left out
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

// What the folder gives as its files are now, read again only once they, the names its extension gives its languages or its grant changed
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
	out := judge(words, s, from(s.extension.Title()))
	out.signature = signature
	p.mu.Lock()
	p.made[s.dir] = out
	p.mu.Unlock()
	return out
}

// Packs of the words of a folder, a language whose words break the rules of icebath's catalogs left out with why, and one icebath does not
// speak left out unless the extension was granted it. The words of the others that would replace icebath's own left out and
// counted
func judge(words languages.Words, s source, where lang.Text) *made {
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
		if !languages.Speaks(id) && !s.granted {
			out.refused[id] = named(id) + " is a language icebath does not speak, which an extension brings only when its manifest grants " +
				"the kind languages."
			continue
		}
		kept := lang.Catalog{}
		for key, entry := range catalog {
			if languages.Replaces(id, key) {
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

// Names of plural forms as a catalog writes them, joined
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

// Packs of the extensions of the profile, read quickly: gathered again after a few seconds or once its extensions changed, each folder
// read again only once its files changed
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

// The language packs of the folder of an extension about to be installed or updated, as its manifest names them: any whose words break the
// rules of icebath's catalogs, or that brings a language icebath does not speak without the grant, refuses it in words. What each brings is
// said before it is installed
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
		got := judge(words, source{dir: root, granted: granted}, from(title))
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
			notes = append(notes, brings(pack, reference, got.replaced[pack.Language]))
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

// What a pack brings, in a sentence or two
func brings(pack languages.Pack, reference map[string]bool, replaced int) string {
	var said string
	if !languages.Speaks(pack.Language) {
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

// Each language pack of the profile's extensions that is left out and why, words left out as they would replace icebath's own, and the
// packs in force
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
			if !languages.Speaks(pack.Language) {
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

// Whether the language the profile speaks is one an extension brings that icebath does not speak itself: every word icebath says to the
// person, approval prompts among it, is then the extension's
func (a audit) spoken(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := a.packs.languages.Host()
	if host == nil {
		return nil, nil
	}
	id := host.For(cfg).ID()
	if languages.Speaks(id) {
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
