package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// skillPages lists the Skills pages that a Settings search finds. The pages for finding skills, the bundles, the sources, the trusted
// projects, the skills that the user changed, the changes that wait for approval and the skills hub settings come at once. The category
// pages, the skill pages, the bundle pages and the skill secrets and skill options sections come from the last skills reading, and
// tui.Remembered reads them again in the background, because reading every skill takes time. The skill secrets and skill options sections
// appear only when a skill asks for them
func skillPages(kit *tui.Kit, service skillsv1connect.SkillsServiceClient, name string) []tui.Page {
	pages := []tui.Page{
		{Title: "Find skills", About: "Browse, search and install skills from the skill hub", Words: "hub install browse", Argument: "hub"},
		{Title: "Bundles", About: "Several skills loaded at once with one slash command", Words: "bundle", Argument: "bundles"},
		{Title: "Sources", About: "GitHub repositories the skill hub searches", Words: "tap repository", Argument: "sources"},
		{Title: "Trusted projects", About: "Project folders whose own skills load", Words: "trust project folder", Argument: "trusted"},
		{Title: "Skills you changed", About: "Built-in skills you edited, and skills you made yourself", Words: "edited publish export import list repair official",
			Argument: changedArg},
		{Title: "Waiting for approval", About: "Skill changes awaiting approval", Words: "pending approve refuse held", Argument: heldArg},
		{Title: sectionTitles[sections[2]], About: sectionAbouts[sections[2]], Argument: sectionOf + sections[2], Keys: []string{sections[2] + "."}},
	}
	return append(pages, tui.Remembered("skills:"+name, func() []tui.Page { return readPages(kit, service, name) })...)
}

// readPages reads the current skills and returns their pages: each category, each skill under its category, each bundle, and the skill
// secrets and skill options sections when a skill asks for them. It returns nil when the skills cannot be read
func readPages(kit *tui.Kit, service skillsv1connect.SkillsServiceClient, name string) []tui.Page {
	scope := &skillsv1.Scope{Profile: name, Directory: workDir(kit)}
	response, err := service.List(kit.Env.Ctx, &skillsv1.ListRequest{Scope: scope, Surface: surface})
	if err != nil {
		return nil
	}
	var bundles []*skillsv1.Bundle
	if bundled, err := service.Bundles(kit.Env.Ctx, &skillsv1.BundlesRequest{Scope: scope}); err == nil {
		bundles = bundled.GetBundles()
	}
	pages := pagesOf(response, bundles)
	held := map[string]bool{sections[0]: response.GetSecrets() > 0, sections[1]: response.GetValues() > 0}
	for _, key := range sections[:2] {
		if held[key] {
			pages = append(pages, tui.Page{Title: sectionTitles[key], About: sectionAbouts[key], Argument: sectionOf + key, Keys: []string{key + "."}})
		}
	}
	return pages
}

// pagesOf returns the search pages for the skills read and the bundles: each category, each skill under its category and each bundle. The
// titles, trails and descriptions a search shows read safe to draw, and each page opens by the name as stored
func pagesOf(response *skillsv1.ListResponse, bundles []*skillsv1.Bundle) []tui.Page {
	pages := []tui.Page{}
	for _, category := range response.GetCategories() {
		about := strings.TrimSuffix(plain(category.GetAbout()), ".")
		if about == "" {
			about = plain(category.GetTitle()) + " skills"
		}
		pages = append(pages, tui.Page{Title: plain(category.GetTitle()), About: about, Words: "skills category", Argument: categoryOf + category.GetName()})
	}
	for _, skill := range response.GetSkills() {
		pages = append(pages, tui.Page{Title: plain(skill.GetName()), Trail: []string{plain(skill.GetCategoryTitle())}, About: plain(skill.GetDescription()),
			Words: "skill", Argument: skillOf + skill.GetName()})
	}
	for _, b := range bundles {
		pages = append(pages, tui.Page{Title: "/" + plain(b.GetSlug()), Trail: []string{"Bundles"}, About: "Skill bundle with " + strs.And(plainAll(b.GetSkills())),
			Words: "bundle " + b.GetName(), Argument: bundleOf + b.GetName()})
	}
	return pages
}

// sectionTitles and sectionAbouts are the option section titles and descriptions that search pages show before the settings are read
var (
	sectionTitles = map[string]string{sections[0]: "Skill secrets", sections[1]: "Skill options", sections[2]: "Skills hub"}
	sectionAbouts = map[string]string{sections[0]: "API keys and other secrets that your skills need", sections[1]: "Values that your installed skills read",
		sections[2]: "How the skills hub signs in to GitHub"}
)

// sectionPage opens an option section from this area over the page. It lists the everyday settings first. It lists the advanced settings in
// place while they are few, and otherwise behind a single row that opens them
func (s *screen) sectionPage(key string) tea.Cmd {
	t := s.kit.Env.Theme
	info := s.options.Info(key)
	if info == nil {
		return s.hub.Fail("The Skills page has no section " + key + ".")
	}
	var shown []*configv1.Setting
	var advanced bool
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   plain(info.GetTitle()),
		Glyph:   t.Glyphs.Settings,
		Key:     Screen + ":" + key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{described(info.GetDescription())} },
		Empty:   func() string { return "No settings yet." },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			everyday, rare := s.options.Own(key)
			shown = everyday
			var behind []string
			behind, _, advanced = s.options.OwnAdvanced(key)
			if !advanced {
				shown = append(shown, rare...)
			}
			cells := make([][]string, 0, len(shown)+1)
			for _, setting := range shown {
				cells = append(cells, s.options.Cells(setting))
			}
			if advanced {
				cells = append(cells, behind)
			}
			return cells
		},
		Detail: func(i int) []string {
			if i >= len(shown) {
				return nil
			}
			return s.options.Detail(shown[i])
		},
		Facts: func(i int) []render.Fact {
			if i >= len(shown) {
				return nil
			}
			return s.options.Facts(shown[i])
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i >= len(shown):
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return s.options.Hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					_, open, _ := s.options.OwnAdvanced(key)
					return open()
				}
				return s.options.Change(shown[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					return nil
				}
				return s.options.Reset(l, shown[i])
			},
		},
	})
	view.ToggleDetail()
	s.options.Watch(view)
	return s.hub.Push(view)
}
