package server

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Find searches the sections and settings of a profile for words: sections first, then by how well the title and description match.
func (s *service) Find(ctx context.Context, request *configv1.FindRequest) (*configv1.FindResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	hits, err := s.find(lang.Of(ctx), cfg.Reading(), request.GetQuery())
	if err != nil {
		return nil, err
	}
	return &configv1.FindResponse{Hits: hits}, nil
}

// candidate is one section or setting a search can find, with the words it is found by and the texts it is ranked on, in English and
// in the language of the request.
type candidate struct {
	hit           *configv1.Hit
	words         string
	titles, about []string
}

// find returns the sections and settings of cfg's profile that hold every word of query without regard to letter case, in English or
// in language l. Sections come before settings, and inside each an exact title before a title that holds the query, before a
// description that does, before the rest, each rank in List order.
//
// A section is found by its title, its description, the label of the service that manages it and the titles of the sections above it.
// A setting is found by the titles of its section and of the sections above that, its title, description, help, key, the value
// shown, its variables and its slash command, and by the same words of each setting its picker sets beside it. Internal settings are
// never found, and a custom setting is found and says so.
func (s *service) find(l *lang.Language, cfg *config.Config, query string) ([]*configv1.Hit, error) {
	english, err := s.listing(cfg, &configv1.ListRequest{Bare: true})
	if err != nil {
		return nil, err
	}
	said := proto.Clone(english).(*configv1.ListResponse)
	spoken(l, said)
	query = strings.ToLower(strings.TrimSpace(query))
	wanted := strings.Fields(query)
	sections := make(map[string]int, len(said.GetSections()))
	for i, section := range said.GetSections() {
		sections[section.GetKey()] = i
	}
	settings := make(map[string]int, len(said.GetSettings()))
	for i, setting := range said.GetSettings() {
		if _, seen := settings[strings.ToLower(setting.GetKey())]; !seen {
			settings[strings.ToLower(setting.GetKey())] = i
		}
	}
	var found []candidate
	for i, section := range said.GetSections() {
		plain := english.GetSections()[i]
		words := []string{section.GetTitle(), section.GetDescription(), plain.GetTitle(), plain.GetDescription(), section.GetKey()}
		words = append(words, above(said, sections, section.GetParent())...)
		words = append(words, above(english, sections, section.GetParent())...)
		if domain := section.GetDomain(); domain != nil {
			words = append(words, domain.GetLabel(), plain.GetDomain().GetLabel())
		}
		found = append(found, candidate{
			hit: &configv1.Hit{Kind: configv1.HitKind_HIT_KIND_SECTION, Key: section.GetKey(), Title: section.GetTitle(),
				Description: section.GetDescription(), Section: section.GetParent()},
			words:  strings.ToLower(strings.Join(words, " ")),
			titles: []string{section.GetTitle(), plain.GetTitle()},
			about:  []string{section.GetDescription(), plain.GetDescription()},
		})
	}
	for i, setting := range said.GetSettings() {
		if setting.GetInternal() || setting.GetEntryOf() != "" {
			continue
		}
		plain := english.GetSettings()[i]
		words := slices.Concat(above(said, sections, setting.GetSection()), above(english, sections, setting.GetSection()))
		group := []*configv1.Setting{setting, plain}
		// The settings a picker sets beside the setting's own value are found with it, by their words as well.
		for _, key := range setting.GetPicker().GetBeside() {
			if at, ok := settings[strings.ToLower(key)]; ok {
				group = append(group, said.GetSettings()[at], english.GetSettings()[at])
			}
		}
		for _, each := range group {
			words = append(words, each.GetTitle(), each.GetDescription(), each.GetHelp(), each.GetKey(), each.GetShown(), each.GetSlash())
			words = append(words, each.GetEnv()...)
		}
		found = append(found, candidate{
			hit: &configv1.Hit{Kind: configv1.HitKind_HIT_KIND_SETTING, Key: setting.GetKey(), Title: setting.GetTitle(),
				Description: setting.GetDescription(), Section: setting.GetSection(), Custom: setting.GetCustom()},
			words:  strings.ToLower(strings.Join(words, " ")),
			titles: []string{setting.GetTitle(), plain.GetTitle()},
			about:  []string{setting.GetDescription(), plain.GetDescription()},
		})
	}
	var hits []*configv1.Hit
	for _, each := range found {
		if !slices.ContainsFunc(wanted, func(word string) bool { return !strings.Contains(each.words, word) }) {
			each.hit.Rank = rankOf(query, each.titles, each.about)
			hits = append(hits, each.hit)
		}
	}
	slices.SortStableFunc(hits, func(a, b *configv1.Hit) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetRank(), b.GetRank()))
	})
	return hits, nil
}

// above returns the titles of the section at key in listing and of every section above it by parent, outermost first. A walk stops after
// as many steps as there are sections, so a cycle of parents ends.
func above(listing *configv1.ListResponse, sections map[string]int, key string) []string {
	var titles []string
	for left := len(sections); key != "" && left > 0; left-- {
		at, there := sections[key]
		if !there {
			break
		}
		section := listing.GetSections()[at]
		titles = append([]string{section.GetTitle()}, titles...)
		key = section.GetParent()
	}
	return titles
}

// rankOf ranks a candidate by the lower-case query: 0 for a title that is the query (or for no query), 1 for a title that holds it, 2
// for a description that holds it and 3 otherwise, in the best of the languages its texts come in.
func rankOf(query string, titles, about []string) int32 {
	if query == "" {
		return 0
	}
	best := int32(3)
	for _, title := range titles {
		switch title = strings.ToLower(title); {
		case title == query:
			return 0
		case strings.Contains(title, query):
			best = min(best, 1)
		}
	}
	for _, text := range about {
		if strings.Contains(strings.ToLower(text), query) {
			best = min(best, 2)
		}
	}
	return best
}
