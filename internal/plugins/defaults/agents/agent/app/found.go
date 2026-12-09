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

// pagesListingKept is how long the sections and settings read for the pages in one area also serve the next area. A Settings search asks
// every area for its pages within a moment, and asks again only after the settings were read again
const pagesListingKept = 2 * time.Second

// pagesListings keeps the sections and settings that the area pages last read for each profile, with the read time
type pagesListings struct {
	mu    sync.Mutex
	known map[string]pagesListing
}

type pagesListing struct {
	listed *configv1.ListResponse
	at     time.Time
}

// listing returns the profile sections and settings for the area pages. It reads them without the values that each setting accepts,
// because the pages never show those values and they take the longest time to find. Areas that ask less than pagesListingKept apart share
// one read, and the later area waits for the earlier read. listing runs off the UI loop, like every Pages function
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

// agentPages lists the pages inside the Agent area for a Settings search: Model shortcuts and a page for each shortcut, Prompt, Your
// personalities and a page for each personality, and Tool loops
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
	pages := []tui.Page{{Title: shortcuts, About: "Short names you can use in place of a model's full name", Words: "aliases",
		Argument: jobShortcuts, Keys: []string{agentconfig.Aliases}}}
	held, order := entriesOf(setting(agentconfig.Aliases))
	for _, name := range order {
		// The provider by its name in the profile: pages read names and titles only, never what takes time to find
		words := shortcutWords(held[name], nil)
		pages = append(pages, tui.Page{Title: name, Trail: []string{shortcuts}, About: "Stands for " + words, Words: words,
			Argument: jobShortcut + name, Keys: []string{agentconfig.Aliases + "." + name + "."}})
	}
	prompt := section(agentconfig.PromptKey)
	pages = append(pages, tui.Page{Title: prompt.GetTitle(), About: prompt.GetDescription(), Argument: jobPrompt,
		Keys: []string{agentconfig.PromptKey + "."}})
	personalities := "Your personalities"
	pages = append(pages, tui.Page{Title: personalities, Trail: []string{prompt.GetTitle()}, About: "Custom personalities that you can pick by name",
		Words: "personality", Argument: jobPersonalities, Keys: []string{agentconfig.Personalities}})
	held, order = entriesOf(setting(agentconfig.Personalities))
	for _, name := range order {
		pages = append(pages, tui.Page{Title: name, Trail: []string{prompt.GetTitle(), personalities}, About: personalityWords(held[name]),
			Words: "personality", Argument: jobOnePersona + name, Keys: []string{agentconfig.Personalities + "." + name + "."}})
	}
	loops := section(agentconfig.LoopKey)
	return append(pages, tui.Page{Title: loops.GetTitle(), About: loops.GetDescription(), Argument: jobLoops, Keys: []string{agentconfig.LoopKey + "."}})
}

// helperPages lists the pages inside Helper models for a Settings search: a page for each side job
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

// subagentPages lists the pages inside Subagents for a Settings search: a single page that covers the subagent method and the settings for
// each method
func (d *desk) subagentPages(kit *tui.Kit, profile string) []tui.Page {
	response, err := d.settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: delegationconfig.Backend, Profile: profile})
	if err != nil {
		return nil
	}
	method := response.GetSetting()
	return []tui.Page{{Title: method.GetTitle(), About: method.GetDescription(), Words: "method backend", Argument: jobMethod,
		Keys: []string{delegationconfig.Backend, delegationconfig.Backends + "."}}}
}
