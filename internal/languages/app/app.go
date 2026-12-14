package app

import (
	"context"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"golang.org/x/text/feature/plural"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	languagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the ID for the Language screen.
const Screen = "language"

// Keymap context for language rows.
const languageContext = "language"

var languageKeys = []keys.Action{
	{ID: "language.use", Context: languageContext, Label: "use", Doc: "Use this language in all profile windows",
		Default: []string{"enter"}},
	{ID: "language.here", Context: languageContext, Label: "here", Doc: "Use this language in this window",
		Default: []string{"w"}},
	{ID: "language.export", Context: languageContext, Label: "export",
		Doc: "Write missing strings to the profile catalogs for translation", Default: []string{"e"}},
}

type screens struct {
	host *app.App
}

// Register adds the Language screen to the terminal app and registers its bundled locale catalogs.
func Register(host *app.App, registry *languages.Registry) {
	host.Register(screens{host: host})
	registry.Register(words{})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	w := &window{host: s.host, service: languagesv1connect.NewLanguageServiceClient(conn),
		settings: configv1connect.NewConfigServiceClient(conn)}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   16,
		Title:   "Language",
		Short:   "Choose the interface language",
		Slash:   []string{"language"},
		Usage:   "[language|auto] [here]",
		Actions: languageKeys,
		Where:   map[string]string{languageContext: "language list"},
		Open:    w.open,
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{languagesconfig.Use: w.follow},
		Pickers: map[string]tui.Picker{languagesconfig.PickLanguage: {Open: w.pick, Shown: w.shown}},
	}}
}

// window tracks per-window and profile language settings and updates active UI translations.
type window struct {
	host     *app.App
	service  languagesv1connect.LanguageServiceClient
	settings configv1connect.ConfigServiceClient
	mu       sync.Mutex
	// own is the window's override language (empty to follow the profile). profile is the last profile setting.
	own, profile string
	// asked increments on each language request so stale async catalog responses are discarded.
	asked int
}

// follow applies profile language changes and updates the window language.
func (w *window) follow(kit *tui.Kit, value string) tea.Cmd {
	var chosen string
	yaml.Unmarshal([]byte(value), &chosen)
	w.mu.Lock()
	w.profile = strings.TrimSpace(chosen)
	w.mu.Unlock()
	return w.speak(kit)
}

// carries reports whether icebath or the terminal UI includes built-in catalogs for id.
func carries(id string) bool {
	return languages.Carries(id, bundle())
}

// wanted resolves the target language ID from the window override, profile setting, system locale, or English.
func (w *window) wanted() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, value := range []string{w.own, w.profile, languages.Computer()} {
		if id, ok := base.Resolve(value, carries); ok {
			return id
		}
		if value != "" && base.Valid(value) && (value == w.own || value == w.profile) {
			return base.Normalize(value)
		}
	}
	return "en"
}

// speak applies bundled catalogs immediately, then asynchronously loads the full profile catalog from the server.
func (w *window) speak(kit *tui.Kit) tea.Cmd {
	id := w.wanted()
	w.mu.Lock()
	w.asked++
	at := w.asked
	w.mu.Unlock()
	w.host.Speak(id)
	return tea.Batch(tui.Language(languages.Carried(id, bundle())), tui.Async(func() func() tea.Cmd {
		response, err := w.service.Catalog(kit.Env.Ctx, &languagesv1.CatalogRequest{Language: id})
		if err != nil {
			return nil
		}
		spoken := languageOf(response)
		return func() tea.Cmd {
			w.mu.Lock()
			current := at == w.asked
			w.mu.Unlock()
			if !current {
				return nil
			}
			return tui.Language(spoken)
		}
	}))
}

// languageOf builds a Language from server catalog entries, falling back to bundled terminal UI layers.
func languageOf(response *languagesv1.CatalogResponse) *base.Language {
	described := response.GetLanguage()
	catalog := base.Catalog{}
	for _, entry := range response.GetEntries() {
		if len(entry.GetForms()) == 0 {
			catalog[entry.GetKey()] = base.Entry{Text: entry.GetText()}
			continue
		}
		made := base.Entry{Forms: map[plural.Form]string{}}
		for name, words := range entry.GetForms() {
			if form, ok := base.FormOf(name); ok {
				made.Forms[form] = words
			}
		}
		catalog[entry.GetKey()] = made
	}
	known := base.Known{ID: described.GetId(), Endonym: described.GetEndonym(), English: described.GetEnglish(), RTL: described.GetRtl()}
	return base.New(known, append([]base.Catalog{catalog}, bundle().Layers(known.ID)...)...)
}

// open handles /language commands: no arguments opens the language list, "<lang>" sets the profile language, "auto" follows the system locale, and appending "here" scopes the change to this window.
func (w *window) open(kit *tui.Kit, argument string) tea.Cmd {
	words := strings.Fields(argument)
	if len(words) == 0 {
		return w.list(kit)
	}
	here := len(words) > 1 && strings.EqualFold(words[len(words)-1], "here")
	if here {
		words = words[:len(words)-1]
	}
	value := strings.Join(words, " ")
	if strings.EqualFold(value, "auto") || strings.EqualFold(value, "automatic") {
		if here {
			return w.choose(kit, "", true, nil)
		}
		return w.choose(kit, "", false, nil)
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Resolve(kit.Env.Ctx, &languagesv1.ResolveRequest{Value: value})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			case response.GetId() == "":
				return kit.WM.Toast(lang.T("Unknown language %s. Run /language to list available languages.", value), wm.Warn,
					wm.DefaultToastTTL)
			}
			return w.choose(kit, response.GetId(), here, nil)
		}
	})
}

// choose sets the language for this window or the profile. An empty id restores the profile or system default.
func (w *window) choose(kit *tui.Kit, id string, here bool, after func(id string)) tea.Cmd {
	if here {
		w.mu.Lock()
		w.own = id
		w.mu.Unlock()
		said := lang.T("This window now follows the profile language.")
		if id != "" {
			said = lang.T("This window now uses %s until it closes.", languages.Carried(id, bundle()).Endonym())
		}
		cmd := w.speak(kit)
		if after != nil {
			after(id)
		}
		return tea.Batch(cmd, kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL))
	}
	return tui.Async(func() func() tea.Cmd {
		_, err := w.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: languagesconfig.Use, Value: strconv.Quote(id)})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			}
			w.mu.Lock()
			w.profile = id
			w.mu.Unlock()
			cmd := w.speak(kit)
			if after != nil {
				after(id)
			}
			if id == "" {
				return tea.Batch(cmd, kit.WM.Toast(lang.T("icebath now uses the system language."), wm.Success, wm.DefaultToastTTL))
			}
			known, _ := base.Describe(id)
			return tea.Batch(cmd, kit.WM.Toast(lang.T("icebath now uses %s.", known.Endonym), wm.Success, wm.DefaultToastTTL))
		}
	})
}

// list opens the Language screen showing available languages, translation coverage, and catalog sources.
func (w *window) list(kit *tui.Kit) tea.Cmd {
	var listed []*languagesv1.Language
	var chosen string
	var failure error
	loaded := false
	var page *cards.List
	page = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Language",
		Glyph:   kit.Env.Theme.Glyphs.Settings,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{languageContext},
		Primary: "language.use",
		Columns: []render.Column{{}, {Title: lang.T("Language")}, {Title: lang.T("English")}, {Title: lang.T("Translated")},
			{Title: lang.T("Source"), Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(listed))
			for i, language := range listed {
				mark := ""
				if language.GetId() == lang.Window().ID() {
					mark = kit.Env.Theme.Glyphs.Active
				}
				rows[i] = []string{mark, language.GetEndonym(), language.GetEnglish(), share(language), strings.Join(language.GetSources(), ", ")}
			}
			return rows
		},
		// Show the profile's configured language in the status footer to keep list rows aligned.
		Status: func() string {
			if chosen == "" {
				return ""
			}
			return lang.T("Profile language: %s", endonym(listed, chosen))
		},
		Empty: func() string { return tui.Waiting(loaded, failure, "") },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"language.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return w.choose(kit, listed[i].GetId(), false, func(id string) {
					chosen = id
					page.Refresh()
				})
			},
			"language.here": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return w.choose(kit, listed[i].GetId(), true, func(string) {
					page.Refresh()
				})
			},
			"language.export": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return w.export(kit, listed[i])
			},
		},
	})
	_, cmd := kit.Show(Screen, page)
	return tea.Batch(cmd, tui.AsyncTo(page, func() func() tea.Cmd {
		response, err := w.service.List(kit.Env.Ctx, &languagesv1.ListRequest{})
		return func() tea.Cmd {
			listed, chosen, failure, loaded = response.GetLanguages(), response.GetChosen(), err, true
			page.Refresh()
			if err != nil {
				return kit.WM.Toast(lang.Reason(err), wm.Error, wm.DefaultToastTTL)
			}
			active := lang.Window().ID()
			for i, l := range listed {
				if l.GetId() == active {
					page.Select(i)
					break
				}
			}
			return nil
		}
	}))
}

// share formats a language's translation coverage as a percentage.
func share(language *languagesv1.Language) string {
	if language.GetTexts() == 0 {
		return ""
	}
	return lang.T("%s%%", lang.Window().Number(100*float64(language.GetSaid())/float64(language.GetTexts())))
}

// endonym returns the native name for the language matching id, or id if not found.
func endonym(listed []*languagesv1.Language, id string) string {
	for _, language := range listed {
		if language.GetId() == id {
			return language.GetEndonym()
		}
	}
	return id
}

// export writes missing strings for a language to the profile catalogs and displays the output path.
func (w *window) export(kit *tui.Kit, language *languagesv1.Language) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Export(kit.Env.Ctx, &languagesv1.ExportRequest{Language: language.GetId()})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			}
			said := lang.N(response.GetTexts(), "Wrote %[1]d missing string for %[2]s to %[3]s.",
				"Wrote %[1]d missing strings for %[2]s to %[3]s.", response.GetTexts(), language.GetEndonym(), response.GetPath())
			return kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL)
		}
	})
}

// pick lists available languages for the language setting.
func (w *window) pick(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	var listed []*languagesv1.Language
	var failure error
	loaded := false
	var list *cards.List
	choose := func(id string) tea.Cmd {
		return tea.Batch(hub.Close(list), ask.Done(map[string]string{ask.Key: strconv.Quote(id)}))
	}
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   ask.Title,
		Glyph:   kit.Env.Theme.Glyphs.Settings,
		Key:     "pick:language:" + ask.Key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return ask.Intro },
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			var rows [][]string
			for _, language := range listed {
				rows = append(rows, []string{language.GetEndonym(), language.GetEnglish()})
			}
			return rows
		},
		Empty: func() string { return tui.Waiting(loaded, failure, "") },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return choose(listed[i].GetId())
			},
		},
	})
	pushed := hub.Push(list)
	var held string
	_ = yaml.Unmarshal([]byte(ask.Values[ask.Key]), &held)
	kit.Emptying(hub, list, ask, held)
	return tea.Batch(pushed, tui.AsyncTo(list, func() func() tea.Cmd {
		response, err := w.service.List(context.WithoutCancel(kit.Env.Ctx), &languagesv1.ListRequest{Profile: ask.Profile})
		return func() tea.Cmd {
			listed, failure, loaded = response.GetLanguages(), err, true
			list.Refresh()
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			for i, l := range listed {
				if l.GetId() == held {
					list.Select(i)
					break
				}
			}
			return nil
		}
	}))
}

// shown returns the selected language's endonym, or an empty string when unset.
func (w *window) shown(ask tui.Ask) string {
	var id string
	yaml.Unmarshal([]byte(ask.Values[ask.Key]), &id)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	known, _ := base.Describe(id)
	return known.Endonym
}
