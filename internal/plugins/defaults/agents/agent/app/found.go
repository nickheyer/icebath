package app

import (
	"sync"
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// pagesListingKept is how long a bare settings listing is cached across area page queries.
const pagesListingKept = 2 * time.Second

// pagesListings caches bare settings listings by profile.
type pagesListings struct {
	mu    sync.Mutex
	known map[string]pagesListing
}

type pagesListing struct {
	listed *configv1.ListResponse
	at     time.Time
}

// listing fetches or returns the cached bare settings listing for profile.
func (d *desk) listing(kit *tui.Kit, profile string) (*configv1.ListResponse, error) {
	d.pagesRead.mu.Lock()
	defer d.pagesRead.mu.Unlock()
	if kept, ok := d.pagesRead.known[profile]; ok && time.Since(kept.at) < pagesListingKept {
		return kept.listed, nil
	}
	listed, err := d.settings.List(kit.Env.Ctx, &configv1.ListRequest{Profile: profile, Bare: true})
	if err != nil {
		return nil, err
	}
	if d.pagesRead.known == nil {
		d.pagesRead.known = map[string]pagesListing{}
	}
	d.pagesRead.known[profile] = pagesListing{listed: listed, at: time.Now()}
	return listed, nil
}

// agentPages returns searchable subpages under the Agent area.
func (d *desk) agentPages(kit *tui.Kit, profile string) []tui.Page {
	listed, err := d.listing(kit, profile)
	if err != nil {
		return nil
	}
	section := func(key string) *configv1.Section {
		for _, each := range listed.GetSections() {
			if each.GetKey() == key {
				return each
			}
		}
		return &configv1.Section{Key: key}
	}
	setting := func(key string) *configv1.Setting {
		for _, each := range listed.GetSettings() {
			if each.GetKey() == key {
				return each
			}
		}
		return nil
	}
	shortcuts := "Model shortcuts"
	pages := []tui.Page{{Title: shortcuts, About: "Short aliases for full model names", Words: "aliases",
		Argument: jobShortcuts, Keys: []string{agentconfig.Aliases}}}
	held, order := entriesOf(setting(agentconfig.Aliases))
	for _, name := range order {
		// Use raw profile names without triggering slow provider lookups.
		words := shortcutWords(held[name], nil)
		pages = append(pages, tui.Page{Title: name, Trail: []string{shortcuts}, About: "Alias for " + words, Words: words,
			Argument: jobShortcut + name, Keys: []string{agentconfig.Aliases + "." + name + "."}})
	}
	prompt := section(agentconfig.PromptKey)
	pages = append(pages, tui.Page{Title: prompt.GetTitle(), About: prompt.GetDescription(), Argument: jobPrompt,
		Keys: []string{agentconfig.PromptKey + "."}})
	personalities := "Your personalities"
	pages = append(pages, tui.Page{Title: personalities, Trail: []string{prompt.GetTitle()}, About: "Custom personalities selectable by name",
		Words: "personality", Argument: jobPersonalities, Keys: []string{agentconfig.Personalities}})
	held, order = entriesOf(setting(agentconfig.Personalities))
	for _, name := range order {
		pages = append(pages, tui.Page{Title: name, Trail: []string{prompt.GetTitle(), personalities}, About: personalityWords(held[name]),
			Words: "personality", Argument: jobOnePersona + name, Keys: []string{agentconfig.Personalities + "." + name + "."}})
	}
	loops := section(agentconfig.LoopKey)
	return append(pages, tui.Page{Title: loops.GetTitle(), About: loops.GetDescription(), Argument: jobLoops, Keys: []string{agentconfig.LoopKey + "."}})
}

// helperPages returns searchable subpages under Helper models.
func (d *desk) helperPages(kit *tui.Kit, profile string) []tui.Page {
	listed, err := d.listing(kit, profile)
	if err != nil {
		return nil
	}
	var pages []tui.Page
	for _, section := range listed.GetSections() {
		if section.GetParent() == auxiliaryconfig.Key {
			pages = append(pages, tui.Page{Title: section.GetTitle(), About: section.GetDescription(), Argument: section.GetKey(),
				Keys: []string{section.GetKey() + "."}})
		}
	}
	return pages
}

// subagentPages returns the searchable subpage under Subagents.
func (d *desk) subagentPages(kit *tui.Kit, profile string) []tui.Page {
	key := profile
	if key == "" && d.here != "" {
		key = d.here
	}
	return kit.Remembered("subagents:"+key, func() []tui.Page {
		response, err := d.settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: delegationconfig.Backend, Profile: profile})
		if err != nil {
			return nil
		}
		method := response.GetSetting()
		return []tui.Page{{Title: method.GetTitle(), About: method.GetDescription(), Words: "method backend", Argument: jobMethod,
			Keys: []string{delegationconfig.Backend, delegationconfig.Backends + "."}}}
	})
}
