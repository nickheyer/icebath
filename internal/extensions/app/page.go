package app

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	host "github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Line of an extension's page or of a review: a fact, one of its settings, the row of its advanced settings, something done to it, or a
// pack the profile installed
type entry struct {
	label, value string
	about        []string
	setting      *configv1.Setting
	advanced     bool
	act          *step
	pack         *extensionsv1.Pack
}

// Cells of a line of a page or a review
func (s *extensions) entryCells(e entry, advanced func() []string) []string {
	switch {
	case e.setting != nil:
		return s.options.Cells(e.setting)
	case e.advanced:
		return advanced()
	case e.act != nil:
		return []string{e.act.title, "", ""}
	}
	return []string{e.label, "", e.value}
}

// The page of one extension: what it is, adds and may do, where it came from, its settings, and turning it on or off, updating, checking,
// restarting and removing it
func (s *extensions) page(name string) tea.Cmd {
	var lines []entry
	var view *cards.List
	advanced := func() []string {
		cells, _, _ := s.advancedOf(name)
		return cells
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   s.title(name),
		Glyph:   s.kit.Env.Theme.Glyphs.Ext,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Shared:  []string{extensionsContext},
		Primary: "hub.use",
		Intro:   func() []string { return s.heading(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			lines = s.lines(name)
			cells := make([][]string, len(lines))
			for i, e := range lines {
				cells[i] = s.entryCells(e, advanced)
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) {
				return nil
			}
			switch e := lines[i]; {
			case e.setting != nil:
				return s.options.Detail(e.setting, view.Cut(i, 2))
			case e.act != nil:
				return []string{e.act.about}
			case e.advanced:
				return []string{"Settings of the extension that few people change."}
			default:
				return e.about
			}
		},
		Empty:   func() string { return "No extension is called " + name + "." },
		OnFocus: func(*cards.List) tea.Cmd { return s.back() },
		Free:    map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			switch e := lines[i]; {
			case e.setting != nil:
				return s.options.Hints(e.setting)
			case e.act != nil:
				return []wm.Hint{{Action: "hub.use", Label: e.act.verb}}
			case e.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch e := lines[i]; {
				case e.setting != nil:
					return s.options.Change(e.setting)
				case e.advanced:
					if _, open, ok := s.advancedOf(name); ok {
						return open()
					}
				case e.act != nil:
					return e.act.run(l)
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if lines[i].setting != nil {
					return s.options.Reset(l, lines[i].setting)
				}
				if e := s.find(name); e != nil {
					return s.remove(e)
				}
				return nil
			},
			"hub.refresh":        func(*cards.List, int) tea.Cmd { return s.refresh() },
			"extensions.toggle":  s.on(name, s.toggle),
			"extensions.verify":  s.on(name, s.verify),
			"extensions.restart": s.on(name, s.restart),
			"extensions.update":  func(*cards.List, int) tea.Cmd { return s.update(name) },
		},
	})
	expanded := view.ToggleDetail()
	s.options.Watch(view)
	s.views.Add(view)
	return tea.Batch(expanded, s.hub.Push(view))
}

// Action on the extension with the name, nothing once it is gone
func (s *extensions) on(name string, act func(e *extensionsv1.Extension) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(*cards.List, int) tea.Cmd {
		if e := s.find(name); e != nil {
			return act(e)
		}
		return nil
	}
}

// Key of whether the extension with the name loads, which its page has a row of its own for in place of the setting
func enabledKey(name string) string { return extensionsconfig.Of(name, extensionsconfig.Enabled) }

// The row that opens the advanced settings an extension declares and the list it opens, false when it declares too few for one
func (s *extensions) advancedOf(name string) ([]string, func() tea.Cmd, bool) {
	e := s.find(name)
	if e == nil || e.GetSettings() == "" {
		return nil, nil, false
	}
	return s.options.OwnAdvanced(e.GetSettings(), enabledKey(name))
}

// Lines over an extension's page: its title and version with how it stands, and what went wrong
func (s *extensions) heading(name string) []string {
	e := s.find(name)
	if e == nil {
		return nil
	}
	t := s.kit.Env.Theme
	out := []string{strings.TrimSpace(e.GetTitle()+" "+e.GetVersion()) + render.Dim(" "+t.Glyphs.Sep+" ", t) + painted(e, s.safe, t)}
	for _, problem := range []string{e.GetProblem(), e.GetFailed()} {
		if problem != "" {
			out = append(out, render.Bad(strs.Full(problem), t))
		}
	}
	return out
}

// What an extension's code runs as by its runtime, and the lines saying so, empty for one of files only
func runsAs(runtime string) (string, []string) {
	switch runtime {
	case "program":
		return "Program", []string{"Its code runs as a program of this computer."}
	case "wasm":
		return "WebAssembly", []string{"Its code runs as WebAssembly inside icebath."}
	}
	return runtime, nil
}

// Facts a person decides on about an extension or a review: its license, tags, the extensions it works with and its manifest's format
func (s *extensions) facts(license string, tags, works []string, portable bool) []entry {
	var out []entry
	if license != "" {
		out = append(out, entry{label: "License", value: license})
	}
	if len(tags) > 0 {
		out = append(out, entry{label: "Tags", value: strings.Join(tags, ", ")})
	}
	if len(works) > 0 {
		titles := make([]string, len(works))
		for i, name := range works {
			titles[i] = s.title(name)
		}
		out = append(out, entry{label: "Works with", value: strings.Join(titles, ", "), about: []string{"Extensions it works together with."}})
	}
	if portable {
		out = append(out, entry{label: "Format", value: "Agent Plugins",
			about: []string{"Its manifest is of the Agent Plugins format, which other agents read too."}})
	}
	return out
}

// Label of what an extension adds of one kind, as many as there are
func kindLabel(noun string, n int) string {
	if n == 1 {
		return strs.Capital(noun)
	}
	return strs.Capital(strs.Plural(noun))
}

// Lines of an extension's page
func (s *extensions) lines(name string) []entry {
	e := s.find(name)
	if e == nil {
		return nil
	}
	var out []entry
	if d := e.GetDescription(); d != "" {
		out = append(out, entry{label: "About", value: strs.Opening(d), about: []string{strs.Full(d)}})
	}
	if author := e.GetAuthor(); author != "" {
		out = append(out, entry{label: "Author", value: author})
	}
	if homepage := e.GetHomepage(); homepage != "" {
		out = append(out, entry{label: "Homepage", value: homepage})
	}
	out = append(out, s.facts(e.GetLicense(), e.GetTags(), e.GetWorks(), e.GetPortable())...)
	if as, about := runsAs(e.GetRuntime()); as != "" {
		out = append(out, entry{label: "Runs", value: as, about: about})
	}
	out = append(out, entry{label: "Source", value: origin(e)})
	if packs := e.GetPacks(); len(packs) > 0 {
		out = append(out, entry{label: "Pack", value: strings.Join(packs, ", "),
			about: []string{"Named by the pack " + strs.And(packs) + ". Removing the pack offers to remove what only it brought."}})
	}
	if at := render.When(e.GetInstalled().AsTime()); at != "" {
		out = append(out, entry{label: "Installed", value: at})
	}
	if at := render.When(e.GetUpdated().AsTime()); at != "" {
		out = append(out, entry{label: "Updated", value: at})
	}
	for _, kind := range e.GetAdds() {
		names := kind.GetNames()
		if len(names) == 0 {
			continue
		}
		if kind.GetSlash() {
			names = slashed(names)
		}
		out = append(out, entry{label: kindLabel(kind.GetNoun(), len(names)), value: strings.Join(names, ", "), about: names})
	}
	if grants := e.GetGrants(); len(grants) > 0 {
		out = append(out, entry{label: "May", value: strs.Count(len(grants), "permission"), about: grants})
	}
	if missing := e.GetMissing(); len(missing) > 0 {
		out = append(out, entry{label: "Needs", value: strings.Join(missing, ", "),
			about: []string{"Set them in your keys file, or install it again to be asked for them."}})
	}
	if key := e.GetSettings(); key != "" {
		shown, advanced := s.section(key, enabledKey(name))
		for _, setting := range shown {
			out = append(out, entry{setting: setting})
		}
		if advanced {
			out = append(out, entry{advanced: true})
		}
	}
	turn := &step{"Turn off", "Sessions go without what it adds from now on.", "turn off", func(*cards.List) tea.Cmd { return s.toggle(e) }}
	if !e.GetOn() {
		turn = &step{"Turn on", "Sessions get what it adds from their next reply.", "turn on", func(*cards.List) tea.Cmd { return s.toggle(e) }}
	}
	update := &step{"Update", "Fetches it again from its source and shows what changed before anything is installed.", "update",
		func(*cards.List) tea.Cmd { return s.update(name) }}
	if available := e.GetUpdate(); available != nil {
		update.title = "Update to " + host.Short(available.GetTo())
		about := []string{newer(available)}
		if checked := render.When(available.GetChecked().AsTime()); checked != "" {
			about = append(about, "Checked "+checked+".")
		}
		update.about = strings.Join(append(about, "Shows what changed before anything is installed."), " ")
	}
	out = append(out, entry{act: turn}, entry{act: update},
		entry{act: &step{"Verify", "Checks its files against those it was installed with.", "verify", func(*cards.List) tea.Cmd { return s.verify(e) }}})
	if runs(e) {
		out = append(out, entry{act: &step{"Restart", "Stops its code and starts it again.", "restart", func(*cards.List) tea.Cmd { return s.restart(e) }}})
	}
	return append(out, entry{act: &step{"Remove", "Removes it from this profile.", "remove", func(*cards.List) tea.Cmd { return s.remove(e) }}})
}

// Installs an extension: one of the catalog picked from its list, or a source typed, the review shown before anything is installed
func (s *extensions) install(source string) tea.Cmd {
	f := s.kit.Flow(s.hub, "Install an extension")
	if source != "" {
		return s.inspect(f, source, "")
	}
	s.hub.Busy("Reading the catalog…")
	return tui.Call(s.hub, func() (*extensionsv1.CatalogResponse, error) {
		return s.service.Catalog(s.kit.Env.Ctx, &extensionsv1.CatalogRequest{Profile: s.profile})
	}, func(response *extensionsv1.CatalogResponse) tea.Cmd {
		s.hub.Quiet()
		return s.catalog(f, response)
	})
}

// Heading of the row that asks where an extension of one's own is
const ownGroup = "Your own"

// The catalog as a list to pick from: the row that asks where an extension of one's own is, then every entry the profile has not installed
// by its shelf, those that can't be installed here last with why, what the highlighted one is, adds, needs and is known for under the
// list, and what the catalog pulled over it. Refreshing it reads the catalog document again rather than the copy kept for a day
func (s *extensions) catalog(f *tui.Flow, response *extensionsv1.CatalogResponse) tea.Cmd {
	t := s.kit.Env.Theme
	var offers []*extensionsv1.Entry
	var intro []string
	// What each row is found by and the heading it is under, made as the catalog is read; its cells made once for each style, the very rows
	// handed back while the catalog and the style stay the same, so a long catalog is neither made nor compared again as it is drawn
	var words, groups []string
	var cells [][]string
	var look theme.ID
	take := func(response *extensionsv1.CatalogResponse) {
		offers, cells = nil, nil
		for _, offer := range response.GetEntries() {
			if !offer.GetInstalled() {
				offers = append(offers, offer)
			}
		}
		// Each shelf in a run of its own, those it can install first, its entries kept in the catalog's order of tier and name
		blocked := func(e *extensionsv1.Entry) int {
			if e.GetProblem() != "" {
				return 1
			}
			return 0
		}
		slices.SortStableFunc(offers, func(a, b *extensionsv1.Entry) int {
			return cmp.Or(strings.Compare(a.GetCategory(), b.GetCategory()), cmp.Compare(blocked(a), blocked(b)))
		})
		words, groups = []string{"address folder git github"}, []string{ownGroup}
		for _, o := range offers {
			words = append(words, strings.Join(slices.Concat([]string{o.GetName(), o.GetDescription(), o.GetRepo(), o.GetLicense()}, o.GetTags(),
				o.GetTools(), o.GetHooks()), " "))
			groups = append(groups, strs.Capital(o.GetCategory()))
		}
		intro = []string{"Pick an extension. You see what it may do before anything is installed."}
		for _, pulled := range response.GetRemoved() {
			if e := s.find(pulled.GetName()); e != nil {
				when := ""
				if date := pulled.GetDate(); date != "" {
					when = " on " + date
				}
				line := e.GetTitle() + " was pulled from the catalog" + when + ". " + strs.Full(pulled.GetReason())
				intro = append(intro, render.Warm(strings.TrimSpace(line), t))
			}
		}
		if e := response.GetError(); e != "" {
			intro = append(intro, render.Bad(strs.Full(e), t))
		}
	}
	take(response)
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Catalog",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ".catalog",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Search:  "Search the catalog",
		Intro:   func() []string { return intro },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			now := s.kit.Env.Theme
			if cells != nil && look == now.ID() {
				return cells
			}
			look = now.ID()
			cells = make([][]string, 0, len(offers)+1)
			cells = append(cells, []string{"From an address or a folder", render.Dim(now.Glyphs.Forward, now), ""})
			for _, offer := range offers {
				stands := tierWord(offer.GetTier(), now)
				if offer.GetProblem() != "" {
					stands = render.Bad("Can't install", now)
				}
				cells = append(cells, []string{cmp.Or(offer.GetTitle(), offer.GetName()), render.Dim(offer.GetVersion(), now), stands})
			}
			return cells
		},
		Group: func(i int) string {
			if i < 0 || i >= len(groups) {
				return ownGroup
			}
			return groups[i]
		},
		Words: func(i int) string {
			if i < 0 || i >= len(words) {
				return ""
			}
			return words[i]
		},
		Detail: func(i int) []string {
			if i <= 0 || i > len(offers) {
				return []string{"GitHub owner/repo, a git address, or a folder of this computer."}
			}
			return s.offered(offers[i-1])
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i > 0 && i <= len(offers) && offers[i-1].GetProblem() != "" {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "choose"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i > 0 && i <= len(offers) {
					if o := offers[i-1]; o.GetProblem() != "" {
						return s.hub.Fail(cmp.Or(o.GetTitle(), o.GetName()) + " can't be installed here. " + strs.Full(o.GetProblem()))
					}
					return s.inspect(f, offers[i-1].GetName(), "")
				}
				fields := []cards.Field{
					{ID: "source", Label: "Source", Required: true, Placeholder: "owner/repo, https://…, or ~/code/my-extension",
						Help: "#folder picks a folder of the repository and @ref a branch or tag, such as owner/repo#extensions/clock@v1.0."},
					{ID: "ref", Label: "Branch or tag", Placeholder: "the repository's default", More: true,
						Help: "Fetched in place of an @ref the source names. A folder of this computer takes none."},
				}
				return f.Ask("Where the extension is.", fields, "Fetch", func(values map[string]string) tea.Cmd {
					return s.inspect(f, strings.TrimSpace(values["source"]), strings.TrimSpace(values["ref"]))
				})
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.hub.Busy("Reading the catalog again…")
				return tui.Call(s.hub, func() (*extensionsv1.CatalogResponse, error) {
					return s.service.Catalog(s.kit.Env.Ctx, &extensionsv1.CatalogRequest{Profile: s.profile, Fresh: true})
				}, func(response *extensionsv1.CatalogResponse) tea.Cmd {
					take(response)
					view.Refresh()
					if e := response.GetError(); e != "" {
						return s.hub.Fail(strs.Full(e))
					}
					return s.hub.Done("Read the catalog again.")
				})
			},
		},
	})
	expanded := view.ToggleDetail()
	return tea.Batch(expanded, f.Show(view))
}

// Word of a tier of the catalog in the color of how far it is trusted
func tierWord(tier string, t theme.Theme) string {
	word := strs.Capital(tier)
	switch tier {
	case "official":
		return render.Good(word, t)
	case "verified":
		return render.Cool(word, t)
	}
	return render.Dim(word, t)
}

// Lines about an entry of the catalog: why it can't be installed here, what it is, adds and needs, what is known of it, and its facts and
// page
func (s *extensions) offered(o *extensionsv1.Entry) []string {
	t := s.kit.Env.Theme
	var out []string
	if problem := o.GetProblem(); problem != "" {
		out = append(out, render.Bad("It can't be installed here. "+strs.Full(problem), t))
	}
	if d := o.GetDescription(); d != "" {
		out = append(out, strs.Full(d))
	}
	var parts []string
	if n := len(o.GetTools()); n > 0 {
		parts = append(parts, strs.Count(n, "tool"))
	}
	if n := len(o.GetHooks()); n > 0 {
		parts = append(parts, strs.Count(n, "hook"))
	}
	if len(parts) > 0 {
		out = append(out, "Adds "+strs.And(parts)+".")
	}
	if needs := o.GetNeeds(); len(needs) > 0 {
		out = append(out, render.Warm("Needs "+strs.And(needs)+" set.", t))
	}
	for _, issue := range o.GetIssues() {
		out = append(out, render.Warm(strs.Full(issue), t))
	}
	var facts []string
	if o.GetDefault() {
		facts = append(facts, "Every profile gets it")
	}
	if license := o.GetLicense(); license != "" {
		facts = append(facts, license)
	}
	if tags := o.GetTags(); len(tags) > 0 {
		facts = append(facts, strings.Join(tags, ", "))
	}
	if page := cmp.Or(o.GetDocs(), o.GetRepo()); page != "" {
		facts = append(facts, page)
	}
	if len(facts) > 0 {
		out = append(out, render.Dim(strings.Join(facts, " "+t.Glyphs.Sep+" "), t))
	}
	return out
}

// Updates an extension: its files fetched again and reviewed before they are installed
func (s *extensions) update(name string) tea.Cmd {
	title := s.title(name)
	f := s.kit.Flow(s.hub, "Update "+title)
	s.hub.Busy("Fetching " + title + "…")
	return tui.Call(s.hub, func() (*extensionsv1.Review, error) {
		return s.service.Update(s.kit.Env.Ctx, &extensionsv1.UpdateRequest{Profile: s.profile, Name: name})
	}, func(r *extensionsv1.Review) tea.Cmd {
		s.hub.Quiet()
		return s.review(f, r)
	})
}

// Fetches a source, at the branch or tag given when one is, and shows its review
func (s *extensions) inspect(f *tui.Flow, source, ref string) tea.Cmd {
	if ref != "" {
		s.hub.Busy("Fetching " + source + " at " + ref + "…")
	} else {
		s.hub.Busy("Fetching " + source + "…")
	}
	return tui.Call(s.hub, func() (*extensionsv1.Review, error) {
		return s.service.Inspect(s.kit.Env.Ctx, &extensionsv1.InspectRequest{Profile: s.profile, Source: source, Ref: ref})
	}, func(r *extensionsv1.Review) tea.Cmd {
		s.hub.Quiet()
		return s.review(f, r)
	})
}

// Word of what a scan found, in the color of what it means
func (s *extensions) scanned(r *extensionsv1.Review) string {
	t := s.kit.Env.Theme
	switch {
	case r.GetDangerous():
		return render.Bad("Dangerous", t)
	case r.GetCaution():
		return render.Warm("Caution", t)
	}
	return render.Good("Passed", t)
}

// Shows what a fetched extension is and may do, then installs it once the person agrees, the values it needs asked first. The review is
// let go of when the person turns it down, and as the page closes when they leave it
func (s *extensions) review(f *tui.Flow, r *extensionsv1.Review) tea.Cmd {
	t := s.kit.Env.Theme
	token := r.GetToken()
	s.waiting[token] = true
	verb, does := "Install", "Installs it into this profile."
	if r.GetReplaces() {
		verb, does = "Update", "Puts these files in place of those installed."
	}
	var rows []entry
	if d := r.GetDescription(); d != "" {
		rows = append(rows, entry{label: "About", value: strs.Opening(d), about: []string{strs.Full(d)}})
	}
	if author := r.GetAuthor(); author != "" {
		rows = append(rows, entry{label: "Author", value: author})
	}
	rows = append(rows, s.facts(r.GetLicense(), r.GetTags(), r.GetWorks(), r.GetPortable())...)
	from := r.GetUrl()
	if c := r.GetCommit(); c != "" {
		from = strings.TrimSpace(from + " at " + host.Short(c))
	}
	if r.GetSource() == "catalog" && from != "" {
		from = "The catalog, " + from
	}
	if from != "" {
		rows = append(rows, entry{label: "From", value: from})
	}
	if r.GetReplaces() {
		rows = append(rows, entry{label: "Replaces", value: r.GetReplacedVersion()})
	}
	if as, about := runsAs(r.GetRuntime()); as != "" {
		rows = append(rows, entry{label: "Runs", value: as, about: about})
	}
	for _, grant := range r.GetGrants() {
		rows = append(rows, entry{label: "May", value: grant, about: []string{grant}})
	}
	if r.GetWidened() {
		rows = append(rows, entry{label: "Changed", value: render.Warm("It asks for more than the version you have", t)})
	}
	if r.GetBuilds() {
		rows = append(rows, entry{label: "Builds", value: "Go source, built with your Go as it installs"})
	}
	for _, note := range r.GetNotes() {
		rows = append(rows, entry{label: "Note", value: render.Warm(note, t), about: []string{note}})
	}
	if report := r.GetReport(); report != "" {
		rows = append(rows, entry{label: "Scan", value: s.scanned(r), about: strings.Split(report, "\n")})
	}
	agree := &step{verb, does, strings.ToLower(verb), func(*cards.List) tea.Cmd { return s.values(f, r, false) }}
	if r.GetDangerous() {
		agree = &step{verb + " anyway", "The scan found something dangerous. Install it only when you trust where it comes from.",
			strings.ToLower(verb), func(*cards.List) tea.Cmd { return s.values(f, r, true) }}
	}
	rows = append(rows, entry{act: agree}, entry{act: &step{"Cancel", "Nothing is installed.", "cancel", func(*cards.List) tea.Cmd {
		return tea.Batch(f.End(), s.cancel(token))
	}}})
	// What a review says never changes, so its rows are made once and handed back as the very rows
	cells := make([][]string, len(rows))
	for i, e := range rows {
		cells[i] = s.entryCells(e, nil)
	}
	view := cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   strings.TrimSpace(r.GetTitle() + " " + r.GetVersion()),
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ".review:" + r.GetName(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"What " + r.GetTitle() + " is and may do. Nothing is installed until you say so."}
		},
		Columns: configapp.Columns,
		Rows:    func() [][]string { return cells },
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].act != nil {
				return []string{rows[i].act.about}
			}
			return rows[i].about
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(rows) && rows[i].act != nil {
				return []wm.Hint{{Action: "hub.use", Label: rows[i].act.verb}}
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if rows[i].act != nil {
					return rows[i].act.run(l)
				}
				return nil
			},
		},
	})
	expanded := view.ToggleDetail()
	view.Select(len(rows) - 2)
	return tea.Batch(expanded, f.Show(view))
}

// Lets go of a review the person turned down
func (s *extensions) cancel(token string) tea.Cmd {
	delete(s.waiting, token)
	return tui.Call(s.hub, func() (*extensionsv1.CancelResponse, error) {
		return s.service.Cancel(s.kit.Env.Ctx, &extensionsv1.CancelRequest{Profile: s.profile, Token: token})
	}, func(*extensionsv1.CancelResponse) tea.Cmd { return nil })
}

// Asks the values an extension needs that are not set, then installs it
func (s *extensions) values(f *tui.Flow, r *extensionsv1.Review, anyway bool) tea.Cmd {
	if len(r.GetMissing()) == 0 {
		return s.put(f, r, nil, anyway)
	}
	var fields []cards.Field
	for _, need := range r.GetMissing() {
		field := cards.Field{ID: need.GetName(), Label: need.GetName(), Help: strings.TrimSpace(need.GetDescription() + " " + need.GetUrl())}
		if need.GetSecret() {
			field.Kind = cards.FieldSecret
		}
		fields = append(fields, field)
	}
	verb := "Install"
	if r.GetReplaces() {
		verb = "Update"
	}
	return f.Ask("Values it needs, kept in your keys file. Leave one empty to set it later.", fields, verb, func(values map[string]string) tea.Cmd {
		return s.put(f, r, values, anyway)
	})
}

// Installs what the review fetched
func (s *extensions) put(f *tui.Flow, r *extensionsv1.Review, values map[string]string, anyway bool) tea.Cmd {
	token := r.GetToken()
	if r.GetReplaces() {
		s.hub.Busy("Updating " + r.GetTitle() + "…")
	} else {
		s.hub.Busy("Installing " + r.GetTitle() + "…")
	}
	return tui.Call(s.hub, func() (*extensionsv1.InstallResponse, error) {
		return s.service.Install(s.kit.Env.Ctx, &extensionsv1.InstallRequest{Profile: s.profile, Token: token, Values: values, Anyway: anyway})
	}, func(response *extensionsv1.InstallResponse) tea.Cmd {
		delete(s.waiting, token)
		e := response.GetExtension()
		named := strings.TrimSpace(e.GetTitle() + " " + e.GetVersion())
		told := named + " is installed and on."
		if !e.GetOn() {
			told = named + " is installed. It stays off, as it was."
		}
		switch {
		case r.GetReplaces() && e.GetVersion() != "":
			told = e.GetTitle() + " is updated to " + e.GetVersion() + "."
		case r.GetReplaces():
			told = e.GetTitle() + " is updated."
		}
		cmds := []tea.Cmd{f.End(), s.hub.Done(told), s.read(e.GetName(), nil), s.options.Load(nil)}
		if s.inUse() {
			cmds = append(cmds, s.shelf.reload(nil))
		}
		return tea.Batch(cmds...)
	})
}
