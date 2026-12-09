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

// Screen id for the languages
const Screen = "language"

// Keymap context for the language rows
const languageContext = "language"

var languageKeys = []keys.Action{
	{ID: "language.use", Context: languageContext, Label: "use", Doc: "Use this language in all profile windows",
		Default: []string{"enter"}},
	{ID: "language.here", Context: languageContext, Label: "here", Doc: "Use this language in this window",
		Default: []string{"w"}},
	{ID: "language.export", Context: languageContext, Label: "export",
		Doc: "Write the texts the language lacks into the profile's own catalogs, for a translator", Default: []string{"e"}},
}

type screens struct {
	host *app.App
}

// Registers the Language screen with the terminal app, and the terminal app's words with the languages host, which speaks them with its
// own bundled catalogs in every language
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
		Where:   map[string]string{languageContext: "the languages"},
		Open:    w.open,
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{languagesconfig.Use: w.follow},
		Pickers: map[string]tui.Picker{languagesconfig.PickLanguage: {Open: w.pick, Shown: w.shown}},
	}}
}

// A window's language: the language it chose for itself, the language its profile chose, and how it speaks
type window struct {
	host     *app.App
	service  languagesv1connect.LanguageServiceClient
	settings configv1connect.ConfigServiceClient
	mu       sync.Mutex
	// The language the window chose for its life, empty while it follows its profile, and the profile's choice when last followed
	own, profile string
	// Count of languages asked for, so the words for a language a later choice replaced are dropped
	asked int
}

// The profile's choice changed, or the app started: the window speaks its own choice, otherwise the profile's choice, otherwise this
// computer's language
func (w *window) follow(kit *tui.Kit, value string) tea.Cmd {
	var chosen string
	yaml.Unmarshal([]byte(value), &chosen)
	w.mu.Lock()
	w.profile = strings.TrimSpace(chosen)
	w.mu.Unlock()
	return w.speak(kit)
}

// Whether icebath or the terminal app carries catalogs for the language
func carries(id string) bool {
	return languages.Carries(id, bundle())
}

// The language the window wants now: its own choice, the profile's choice, this computer's language, or English. A language counts when
// icebath or the terminal app carries catalogs for it, or when the window or its profile chose it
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

// Speaks the language the window wants: at once in the words icebath and the terminal app carry, then in every layer the server has for
// the profile, with the terminal app's words for texts the server has no words for. The server answers the window's requests in it too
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

// The language a window speaks with the entries the server sent for it, then with the terminal app's words for texts the server has no
// words for. A server without the terminal app linked in lacks the words for the kit and the Language screen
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

// /language with no argument lists the languages. With a language, every window on the profile speaks it, and auto follows this computer
// again. With here after it, only this window speaks it, and auto here makes the window follow the profile again
func (w *window) open(kit *tui.Kit, argument string) tea.Cmd {
	words := strings.Fields(argument)
	if len(words) == 0 {
		return w.list(kit)
	}
	here := len(words) > 1 && strings.EqualFold(words[len(words)-1], "here")
	value := words[0]
	if strings.EqualFold(value, "auto") || strings.EqualFold(value, "automatic") {
		if here {
			return w.choose(kit, "", true)
		}
		return w.choose(kit, "", false)
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Resolve(kit.Env.Ctx, &languagesv1.ResolveRequest{Value: value})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			case response.GetId() == "":
				return kit.WM.Toast(lang.T("icebath has no language %s. /language lists those it has.", value), wm.Warn,
					wm.DefaultToastTTL)
			}
			return w.choose(kit, response.GetId(), here)
		}
	})
}

// Makes this window, or every window on the profile, speak the language by its id. An empty id means this computer's language, or the
// profile's language again
func (w *window) choose(kit *tui.Kit, id string, here bool) tea.Cmd {
	if here {
		w.mu.Lock()
		w.own = id
		w.mu.Unlock()
		said := lang.T("This window follows the profile's language again.")
		if id != "" {
			said = lang.T("This window speaks %s until it closes.", languages.Carried(id, bundle()).Endonym())
		}
		return tea.Batch(w.speak(kit), kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL))
	}
	return tui.Async(func() func() tea.Cmd {
		_, err := w.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: languagesconfig.Use, Value: strconv.Quote(id)})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			}
			if id == "" {
				return kit.WM.Toast(lang.T("icebath speaks this computer's language from now on."), wm.Success, wm.DefaultToastTTL)
			}
			known, _ := base.Describe(id)
			return kit.WM.Toast(lang.T("icebath speaks %s from now on.", known.Endonym), wm.Success, wm.DefaultToastTTL)
		}
	})
}

// Lists the profile's languages: each with its own name, its English name, the share of icebath it says and where its words come from.
// The row for the window's language is marked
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
		Columns: []render.Column{{}, {Title: lang.T("Language")}, {Title: lang.T("In English")}, {Title: lang.T("Said")},
			{Title: lang.T("From"), Flex: 1}},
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
		// The profile's chosen language sits in the frame's trailer, so no row moves when it is read
		Status: func() string {
			if chosen == "" {
				return ""
			}
			return lang.T("The profile speaks %s.", endonym(listed, chosen))
		},
		Empty: func() string { return tui.Waiting(loaded, failure, "") },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"language.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return w.choose(kit, listed[i].GetId(), false)
			},
			"language.here": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(listed) {
					return nil
				}
				return w.choose(kit, listed[i].GetId(), true)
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
			if err != nil {
				return kit.WM.Toast(lang.Reason(err), wm.Error, wm.DefaultToastTTL)
			}
			return nil
		}
	}))
}

// How much of icebath a language says in its own words, as a share
func share(language *languagesv1.Language) string {
	if language.GetTexts() == 0 {
		return ""
	}
	return lang.T("%s%%", lang.Window().Number(100*float64(language.GetSaid())/float64(language.GetTexts())))
}

// The name a listed language calls itself, found by its id
func endonym(listed []*languagesv1.Language, id string) string {
	for _, language := range listed {
		if language.GetId() == id {
			return language.GetEndonym()
		}
	}
	return id
}

// Writes the texts the language lacks into the profile's own catalogs, saying where
func (w *window) export(kit *tui.Kit, language *languagesv1.Language) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.Export(kit.Env.Ctx, &languagesv1.ExportRequest{Language: language.GetId()})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Error(err), wm.Error, wm.DefaultToastTTL)
			}
			said := lang.N(response.GetTexts(), "The text %[2]s lacks is in %[3]s, to translate.",
				"The %[1]d texts %[2]s lacks are in %[3]s, to translate.", response.GetTexts(), language.GetEndonym(), response.GetPath())
			return kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL)
		}
	})
}

// pick lists the profile's languages for the language setting.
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
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			return nil
		}
	}))
}

// shown returns the chosen language's own name, or nothing when none is chosen.
func (w *window) shown(ask tui.Ask) string {
	var id string
	yaml.Unmarshal([]byte(ask.Values[ask.Key]), &id)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	known, _ := base.Describe(id)
	return known.Endonym
}
