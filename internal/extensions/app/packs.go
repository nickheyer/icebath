package app

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/rs/zerolog/log"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	host "github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The page of packs: installing one, what one would do, exporting the profile's own, and the packs installed with what each lacks, each
// opened to remove it
func (s *extensions) packsPage() tea.Cmd {
	var records []*extensionsv1.Pack
	var loaded bool
	var failed error
	var view *cards.List
	var rows []entry
	reload := func() tea.Cmd {
		ctx := s.kit.Env.Ctx
		return tui.Async(func() func() tea.Cmd {
			response, err := s.service.Packs(ctx, &extensionsv1.PacksRequest{Profile: s.profile})
			return func() tea.Cmd {
				loaded, failed, records = true, err, response.GetPacks()
				view.Refresh()
				return nil
			}
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Packs",
		Glyph:   s.kit.Env.Theme.Glyphs.Ext,
		Key:     Screen + ".packs",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"A pack names extensions pinned to their commits, settings to seed and skills, installed in one go. Packs " +
				"installed are remembered, so removing one offers to remove what only it brought."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows = []entry{
				{act: &step{"Install a pack", "From a file of this computer or an https address. You see what it does first.", "install",
					func(*cards.List) tea.Cmd { return s.askPack(reload) }}},
				{act: &step{"Export your extensions", "A pack of your extensions at their commits, their settings and your skills.", "export",
					func(*cards.List) tea.Cmd { return s.exportPack() }}},
			}
			for _, record := range records {
				state := render.Good("Whole", s.kit.Env.Theme)
				if n := len(record.GetGaps()); n > 0 {
					state = render.Warm("Lacks "+strs.Count(n, "part"), s.kit.Env.Theme)
				}
				rows = append(rows, entry{label: record.GetName(), value: state, about: packAbout(record), pack: record})
			}
			cells := make([][]string, len(rows))
			for i, e := range rows {
				if e.pack != nil {
					cells[i] = []string{e.label, render.Dim(e.pack.GetVersion(), s.kit.Env.Theme), e.value}
					continue
				}
				cells[i] = s.entryCells(e, nil)
			}
			return cells
		},
		Group: func(i int) string {
			if i >= 0 && i < len(rows) && rows[i].pack != nil {
				return installedGroup
			}
			return moreGroup
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].act != nil {
				return []string{rows[i].act.about}
			}
			return rows[i].about
		},
		Empty: func() string { return tui.Waiting(loaded, failed, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0 || i >= len(rows):
				return nil
			case rows[i].pack != nil:
				return []wm.Hint{{Action: "hub.use", Label: "install again"}, {Action: "hub.remove", Label: "remove"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: rows[i].act.verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch {
				case i < 0 || i >= len(rows):
					return nil
				case rows[i].pack != nil:
					return s.showPack(s.kit.Flow(s.hub, "Install a pack"), rows[i].pack.GetSource(), reload)
				}
				return rows[i].act.run(l)
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(rows) && rows[i].pack != nil {
					return s.removePack(rows[i].pack, reload)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return reload() },
		},
	})
	expanded := view.ToggleDetail()
	return tea.Batch(expanded, s.hub.Push(view), reload())
}

// Lines about a pack installed: where it came from and when, what it named and brought, and what it lacks now
func packAbout(record *extensionsv1.Pack) []string {
	out := []string{"From " + record.GetSource() + ", installed " + render.When(record.GetInstalled().AsTime()) + "."}
	if author := record.GetAuthor(); author != "" {
		out = append(out, "By "+author+".")
	}
	if parts := record.GetParts(); len(parts) > 0 {
		out = append(out, "Names "+strs.And(parts)+".")
	}
	if brought := slices.Concat(record.GetBrought(), record.GetSkills()); len(brought) > 0 {
		out = append(out, "Brought "+strs.And(brought)+".")
	}
	if seeded := record.GetSeeded(); len(seeded) > 0 {
		out = append(out, "Set "+strs.Count(len(seeded), "setting")+".")
	}
	for _, gap := range record.GetGaps() {
		out = append(out, "Lacks: "+strs.Full(gap))
	}
	if len(record.GetGaps()) > 0 {
		out = append(out, "Installing it again finishes it.")
	}
	return out
}

// Asks where a pack is, then shows what it would do
func (s *extensions) askPack(reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, "Install a pack")
	fields := []cards.Field{{ID: "source", Label: "Pack", Required: true, Path: cards.PathFile,
		Placeholder: "~/packs/voice.yaml or https://…", Help: "A YAML file of this computer, or its https address."}}
	return f.Ask("Where the pack is.", fields, "Read", func(values map[string]string) tea.Cmd {
		return s.showPack(f, strings.TrimSpace(values["source"]), reload)
	})
}

// Reads a pack and fetches what it names, then shows what installing it does
func (s *extensions) showPack(f *tui.Flow, source string, reload func() tea.Cmd) tea.Cmd {
	s.hub.Busy("Reading " + source + " and fetching what it names…")
	return tui.Call(s.hub, func() (*extensionsv1.PackReview, error) {
		return s.service.ShowPack(s.kit.Env.Ctx, &extensionsv1.ShowPackRequest{Profile: s.profile, Source: source})
	}, func(r *extensionsv1.PackReview) tea.Cmd {
		s.hub.Quiet()
		s.packsWaiting[r.GetToken()] = true
		return s.packReview(f, r, reload)
	})
}

// What installing a pack does, part by part: each extension with its pin, its tier, what it may do and what needs the person's own word;
// each setting from what to what; each skill. Nothing is installed until the person says so, and what the pack fetched is let go of when
// they turn it down or leave
func (s *extensions) packReview(f *tui.Flow, r *extensionsv1.PackReview, reload func() tea.Cmd) tea.Cmd {
	t := s.kit.Env.Theme
	var rows []entry
	if d := r.GetDescription(); d != "" {
		rows = append(rows, entry{label: "About", value: strs.Opening(d), about: []string{strs.Full(d)}})
	}
	if author := r.GetAuthor(); author != "" {
		rows = append(rows, entry{label: "Author", value: author})
	}
	rows = append(rows, entry{label: "From", value: r.GetSource()})
	for _, part := range r.GetParts() {
		rows = append(rows, s.packPart(part))
	}
	for _, setting := range r.GetSettings() {
		e := entry{label: setting.GetTitle() + " of " + setting.GetExtension()}
		switch {
		case setting.GetProblem() != "":
			e.value, e.about = render.Bad("Not set", t), []string{strs.Full(setting.GetProblem())}
		case setting.GetKept():
			e.value, e.about = "Stays "+setting.GetFrom(), []string{"You set it already, so the pack leaves your value."}
		default:
			e.value = setting.GetFrom() + " " + t.Glyphs.Forward + " " + setting.GetTo()
			e.about = []string{"The pack sets " + setting.GetKey() + " from " + setting.GetFrom() + " to " + setting.GetTo() + "."}
		}
		rows = append(rows, e)
	}
	for _, skill := range r.GetSkills() {
		e := entry{label: "Skill " + skill.GetId()}
		switch {
		case skill.GetProblem() != "":
			e.value, e.about = render.Bad("Can't install", t), []string{strs.Full(skill.GetProblem())}
		case skill.GetInstalled():
			e.value = render.Dim("Installed already", t)
		default:
			e.value = strs.Capital(skill.GetTrust())
			e.about = []string{"From " + skill.GetSource() + ", scanned by the skills hub as it installs: it goes in only when the scan lets it."}
		}
		rows = append(rows, e)
	}
	token := r.GetToken()
	rows = append(rows, entry{act: &step{"Install the pack", "Installs every part. Those that need your own word ask for it first.", "install",
		func(*cards.List) tea.Cmd { return s.decidePack(f, r, reload) }}},
		entry{act: &step{"Cancel", "Nothing is installed.", "cancel", func(*cards.List) tea.Cmd {
			return tea.Batch(f.End(), s.cancelPack(token))
		}}})
	cells := make([][]string, len(rows))
	for i, e := range rows {
		cells[i] = s.entryCells(e, nil)
	}
	view := cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   strings.TrimSpace(r.GetName() + " " + r.GetVersion()),
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ".pack:" + r.GetName(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"What the pack " + r.GetName() + " installs, sets and brings. Nothing is installed until you say so."}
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
				if i >= 0 && i < len(rows) && rows[i].act != nil {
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

// Row of one extension of a pack: its title and pin, and how installing it would go
func (s *extensions) packPart(part *extensionsv1.PackPart) entry {
	t := s.kit.Env.Theme
	pin := host.Short(part.GetRef())
	e := entry{label: strs.Filled(part.GetTitle(), part.GetShown())}
	switch {
	case part.GetProblem() != "":
		e.value, e.about = render.Bad("Can't install", t), []string{part.GetShown() + " at " + pin + ".", strs.Full(part.GetProblem())}
		return e
	case part.GetInstalled():
		e.value, e.about = render.Dim("Installed already", t), []string{part.GetShown() + " is installed at " + pin + " already."}
		return e
	}
	r := part.GetReview()
	about := []string{strings.TrimSpace(r.GetVersion()+" at "+pin) + ", " + strs.Filled(r.GetUrl(), part.GetShown()) + "."}
	if tier := r.GetTier(); tier != "" {
		about = append(about, "The catalog lists it as "+tier+".")
	}
	about = append(about, r.GetGrants()...)
	about = append(about, r.GetNotes()...)
	for _, need := range r.GetMissing() {
		about = append(about, "It needs "+need.GetName()+", which is not set. You are asked for it as the pack installs.")
	}
	if report := r.GetReport(); report != "" {
		about = append(about, strings.Split(report, "\n")...)
	}
	e.value = tierWord(strs.Filled(r.GetTier(), "community"), t)
	if asks := part.GetAsks(); len(asks) > 0 {
		e.value = render.Warm("Asks you first", t)
		for _, ask := range asks {
			about = append(about, "Needs your own word: "+ask)
		}
	}
	if r.GetDangerous() {
		e.value = render.Bad("Dangerous", t)
	}
	e.about = about
	return e
}

// Asks the person's own word for each part that needs it, then the values each part needs, then installs the pack with what they said
func (s *extensions) decidePack(f *tui.Flow, r *extensionsv1.PackReview, reload func() tea.Cmd) tea.Cmd {
	var agreed, anyway []string
	values := map[string]*extensionsv1.PackValues{}
	parts := r.GetParts()
	var ask func(i int) tea.Cmd
	var fill func(i int) tea.Cmd
	ask = func(i int) tea.Cmd {
		for ; i < len(parts); i++ {
			part := parts[i]
			if part.GetReview() == nil || len(part.GetAsks()) == 0 && !part.GetReview().GetDangerous() {
				continue
			}
			name, title, at := part.GetName(), strs.Filled(part.GetTitle(), part.GetName()), i
			question := title + " needs your own word beside the pack's.\n" + strings.Join(part.GetAsks(), "\n")
			yes := tui.Choice{ID: "yes", Title: "Install it", Detail: "It goes in with the pack"}
			if part.GetReview().GetDangerous() {
				yes = tui.Choice{ID: "anyway", Title: "Install it anyway", Detail: "The scan found something dangerous in it"}
			}
			choices := []tui.Choice{yes, {ID: "no", Title: "Leave it out", Detail: "The rest of the pack goes in without it"}}
			return f.PickVerb(question, choices, "no", "Next", func(choice tui.Choice) tea.Cmd {
				switch choice.ID {
				case "anyway":
					agreed, anyway = append(agreed, name), append(anyway, name)
				case "yes":
					agreed = append(agreed, name)
				}
				return ask(at + 1)
			})
		}
		return fill(0)
	}
	fill = func(i int) tea.Cmd {
		for ; i < len(parts); i++ {
			part := parts[i]
			review := part.GetReview()
			if review == nil || len(review.GetMissing()) == 0 || len(part.GetAsks()) > 0 && !slices.Contains(agreed, part.GetName()) {
				continue
			}
			var fields []cards.Field
			for _, need := range review.GetMissing() {
				field := cards.Field{ID: need.GetName(), Label: need.GetName(), Help: strings.TrimSpace(need.GetDescription() + " " + need.GetUrl())}
				if need.GetSecret() {
					field.Kind = cards.FieldSecret
				}
				fields = append(fields, field)
			}
			name, at := part.GetName(), i
			intro := "Values " + strs.Filled(part.GetTitle(), name) + " needs, kept in your keys file. Leave one empty to set it later."
			return f.Ask(intro, fields, "Next", func(given map[string]string) tea.Cmd {
				values[name] = &extensionsv1.PackValues{Values: given}
				return fill(at + 1)
			})
		}
		return s.putPack(f, r, &extensionsv1.InstallPackRequest{Profile: s.profile, Token: r.GetToken(), Values: values, Agreed: agreed,
			Anyway: anyway}, reload)
	}
	return ask(0)
}

// Installs a pack as the person answered for it, then shows what became of each part
func (s *extensions) putPack(f *tui.Flow, r *extensionsv1.PackReview, request *extensionsv1.InstallPackRequest,
	reload func() tea.Cmd) tea.Cmd {
	s.hub.Busy("Installing the pack " + r.GetName() + "…")
	return tui.Call(s.hub, func() (*extensionsv1.InstallPackResponse, error) {
		return s.service.InstallPack(s.kit.Env.Ctx, request)
	}, func(response *extensionsv1.InstallPackResponse) tea.Cmd {
		delete(s.packsWaiting, r.GetToken())
		steps := response.GetSteps()
		done := 0
		for _, step := range steps {
			if step.GetDone() {
				done++
			}
		}
		told := "The pack " + r.GetName() + " is installed."
		cmds := []tea.Cmd{s.read("", nil), s.options.Load(nil), reload()}
		if s.inUse() {
			cmds = append(cmds, s.shelf.reload(nil))
		}
		if done < len(steps) {
			told = strs.Number(float64(done)) + " of " + strs.Count(len(steps), "part") + " of " + r.GetName() + " went in. Installing it again " +
				"finishes it."
			cmds = append(cmds, s.hub.Fail(told), f.Show(s.packSteps(r.GetName(), steps)))
			return tea.Batch(cmds...)
		}
		return tea.Batch(append(cmds, f.End(), s.hub.Done(told))...)
	})
}

// What became of each part of a pack as it installed
func (s *extensions) packSteps(name string, steps []*extensionsv1.PackStep) *cards.Page {
	t := s.kit.Env.Theme
	return cards.NewPage(s.kit.Env, cards.PageSpec{Title: "What became of " + name, Key: Screen + ".packed:" + name,
		Lines: func(int) []string {
			out := make([]string, 0, len(steps))
			for _, step := range steps {
				if step.GetDone() {
					out = append(out, render.Good("✓", t)+" "+step.GetSaid())
				} else {
					out = append(out, render.Bad("✗", t)+" "+step.GetSaid())
				}
			}
			return out
		}})
}

// Lets go of a pack the person turned down
func (s *extensions) cancelPack(token string) tea.Cmd {
	delete(s.packsWaiting, token)
	return tui.Call(s.hub, func() (*extensionsv1.CancelPackResponse, error) {
		return s.service.CancelPack(s.kit.Env.Ctx, &extensionsv1.CancelPackRequest{Profile: s.profile, Token: token})
	}, func(*extensionsv1.CancelPackResponse) tea.Cmd { return nil })
}

// Lets go of the packs the page read that the person left without installing or turning down, as the page leaves the screen
func (s *extensions) letGoPacks() tea.Cmd {
	if len(s.packsWaiting) == 0 {
		return nil
	}
	var tokens []string
	for token := range s.packsWaiting {
		tokens = append(tokens, token)
	}
	clear(s.packsWaiting)
	ctx, service, name := s.kit.Env.Ctx, s.service, s.profile
	return tui.Async(func() func() tea.Cmd {
		for _, token := range tokens {
			if _, err := service.CancelPack(ctx, &extensionsv1.CancelPackRequest{Profile: name, Token: token}); err != nil {
				log.Warn().Err(err).Msg("A pack read for review was not let go of")
			}
		}
		return func() tea.Cmd { return nil }
	})
}

// Asks the name of the pack, whether it holds only the extensions turned on and where to write it, then exports it
func (s *extensions) exportPack() tea.Cmd {
	f := s.kit.Flow(s.hub, "Export your extensions")
	fields := []cards.Field{
		{ID: "name", Label: "Name", Placeholder: "my-icebath-pack"},
		{ID: "on", Label: "Only those turned on", Kind: cards.FieldBool, Value: "false"},
		{ID: "path", Label: "Write it to", Path: cards.PathFile, Placeholder: "shown here when empty",
			Help: "A file of this computer the pack is written to, such as ~/packs/mine.yaml."},
	}
	return f.Ask("A pack of your extensions at the commits they are installed at, the settings you changed and your skills. Secrets "+
		"never go in it.", fields, "Export", func(values map[string]string) tea.Cmd {
		request := &extensionsv1.ExportPackRequest{Profile: s.profile, Name: strings.TrimSpace(values["name"]), On: values["on"] == "true",
			Path: strings.TrimSpace(values["path"])}
		s.hub.Busy("Exporting your extensions…")
		return tui.Call(s.hub, func() (*extensionsv1.ExportPackResponse, error) {
			return s.service.ExportPack(context.WithoutCancel(s.kit.Env.Ctx), request)
		}, func(response *extensionsv1.ExportPackResponse) tea.Cmd {
			left := ""
			if n := len(response.GetLeft()); n > 0 {
				left = " " + strs.Count(n, "part") + " stayed out: " + strings.Join(response.GetLeft(), "; ") + "."
			}
			if path := response.GetPath(); path != "" {
				return tea.Batch(f.End(), s.hub.Done("Wrote the pack to "+path+"."+left))
			}
			text := strings.Split(strings.TrimRight(response.GetText(), "\n"), "\n")
			page := cards.NewPage(s.kit.Env, cards.PageSpec{Title: "Your pack", Key: Screen + ".exported",
				Lines: func(int) []string { return text }})
			return tea.Batch(f.Show(page), s.hub.Done("Exported your extensions."+left))
		})
	})
}

// Asks whether removing a pack takes along what only it brought, then forgets it
func (s *extensions) removePack(record *extensionsv1.Pack, reload func() tea.Cmd) tea.Cmd {
	name := record.GetName()
	f := s.kit.Flow(s.hub, "Remove the pack "+name)
	choices := []tui.Choice{{ID: "keep", Title: "Keep what it installed", Detail: "The pack is forgotten, its extensions and skills stay",
		Verb: "Remove"}}
	if only := slices.Concat(record.GetOnly(), record.GetOnlySkills()); len(only) > 0 {
		choices = append(choices, tui.Choice{ID: "take", Title: "Remove what only it brought", Detail: strs.And(only), Verb: "Remove"})
	}
	return f.PickVerb("Remove the pack "+name+"?", choices, "keep", "Remove", func(choice tui.Choice) tea.Cmd {
		s.hub.Busy("Removing the pack " + name + "…")
		return tui.Call(s.hub, func() (*extensionsv1.RemovePackResponse, error) {
			return s.service.RemovePack(s.kit.Env.Ctx, &extensionsv1.RemovePackRequest{Profile: s.profile, Name: name, Take: choice.ID == "take"})
		}, func(response *extensionsv1.RemovePackResponse) tea.Cmd {
			var failed []string
			for _, step := range response.GetSteps() {
				if !step.GetDone() {
					failed = append(failed, step.GetSaid())
				}
			}
			cmds := []tea.Cmd{f.End(), reload(), s.load(""), s.options.Load(nil)}
			if s.inUse() {
				cmds = append(cmds, s.shelf.reload(nil))
			}
			if len(failed) > 0 {
				return tea.Batch(append(cmds, s.hub.Fail(strings.Join(failed, " ")))...)
			}
			return tea.Batch(append(cmds, s.hub.Done("Removed the pack "+name+"."))...)
		})
	})
}
