package app

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Skills a page of the skill hub shows
const hubPage = 50

// Registries the skill hub searches, by the name the service takes, every one of them first
var registries = []tui.Choice{
	{ID: "all", Title: "Every registry", Detail: "Search them all, official skills first"},
	{ID: "official", Title: "Official", Detail: "Skills icebath makes"},
	{ID: "skills-sh", Title: "skills.sh"}, {ID: "well-known", Title: "Well-known sites"}, {ID: "github", Title: "GitHub", Detail: "Your sources too"},
	{ID: "clawhub", Title: "ClawHub"}, {ID: "lobehub", Title: "LobeHub"}, {ID: "browse-sh", Title: "browse.sh"}, {ID: "nvidia", Title: "NVIDIA"},
	{ID: "openai", Title: "OpenAI"}, {ID: "anthropic", Title: "Anthropic"}, {ID: "huggingface", Title: "Hugging Face"},
	{ID: "voltagent", Title: "VoltAgent"}, {ID: "gstack", Title: "gstack"}, {ID: "minimax", Title: "MiniMax"},
	{ID: "weights & biases", Title: "Weights & Biases"}, {ID: "qdrant", Title: "Qdrant"}, {ID: "pinecone", Title: "Pinecone"},
}

// Title of a registry, its name when the page does not know it. A skill of a GitHub repository the hub knows is labelled by its provider
// as the hub writes it, which names the same registry in another case
func registry(id string) string {
	for _, r := range registries {
		if strings.EqualFold(r.ID, id) {
			return r.Title
		}
	}
	return id
}

// One page of the skill hub: what a browse or a search found, and the registries that were too slow
type found struct {
	skills []*skillsv1.HubSkill
	pages  int32
	late   []string
}

// Row of the skill hub: a skill, something the page does, or a step to the next or the page before
type hubRow struct {
	skill *skillsv1.HubSkill
	act   *act
	step  int
}

// Opens the skill hub: searching it, the registry it searches, installing a skill by name and updating your skills, then every skill the
// registries offer a page at a time, or those a search found; enter installs one, or reads one installed already
func (s *screen) findSkills() tea.Cmd {
	var (
		page   found
		loaded bool
		failed error
		list   *cards.List
		rows   []hubRow
		// Readings asked for, of which only the last is shown, so a page asked for before another can't come after it, and the readings
		// shown
		asked, answers int
		// Cells as last made and what they were made of: the readings of the registries shown, the reading of your skills, the page, the
		// search, the registry and the theme
		made struct {
			ok               bool
			answers, gen, at int
			query, source    string
			look             theme.ID
			cells            [][]string
		}
	)
	s.page = max(s.page, 1)
	reload := func() tea.Cmd {
		if s.query != "" {
			s.hub.Busy("Searching the skill registries…")
		} else {
			s.hub.Busy("Reading the skill registries…")
		}
		asked++
		scope, query, source, at, mine := s.scope(), s.query, s.source, s.page, asked
		return tui.Async(func() func() tea.Cmd {
			got, err := s.browse(scope, query, source, at)
			return func() tea.Cmd {
				if mine != asked {
					return nil
				}
				// A note said since, such as how an install went, is left as it is
				if s.hub.Waiting() {
					s.hub.Quiet()
				}
				if err == nil {
					page = got
				}
				failed, loaded = err, true
				answers++
				if list != nil {
					list.Refresh()
				}
				return nil
			}
		})
	}
	// Once a skill is installed the registries are read again for what they now mark as installed, and your skills for what the page and
	// the pages under it say of them
	installed := func() tea.Cmd { return tea.Batch(reload(), s.reload()) }
	t := s.kit.Env.Theme
	// Updates are of the skills installed from the hub, and the row shows with none too, for the records of installs whose folder is gone
	acts := func() []*act {
		return []*act{
			{title: "Search", value: s.query, about: "Searches the registries by name, description and tags.", verb: "search", opens: true,
				run: func(*cards.List) tea.Cmd { return s.search(reload) }},
			{title: "Registry", value: registry(cmp.Or(s.source, "all")), about: "Which registry of the skill hub the page lists and searches.",
				verb: "change", run: func(*cards.List) tea.Cmd { return s.pickRegistry(reload) }},
			{title: "Install by name", about: "A skill you know the name, the identifier or the address of.", verb: "install", opens: true,
				run: func(*cards.List) tea.Cmd { return s.installByName(installed) }},
			{title: "Updates", value: counted(len(s.hubSkills()), "skill"), about: "Whether your skills from the hub have newer versions, and getting them.",
				verb: "open", opens: true, run: func(*cards.List) tea.Cmd { return s.updates() }},
		}
	}
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Find skills",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":hub",
		Context: context,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Pick:    true,
		Search:  "Search this page",
		Intro: func() []string {
			lines := []string{"Skills you can install from the registries of the skill hub."}
			again := s.kit.Env.Keys.Display("hub.refresh") + " tries again."
			switch {
			case !loaded:
			case failed != nil:
				lines = append(lines, render.Warm("The registries could not be read. "+tui.Reason(failed), t))
			case len(page.skills) == 0 && s.query != "":
				lines = append(lines, render.Warm("Nothing in the registries matches “"+s.query+"”.", t))
			case len(page.skills) == 0:
				lines = append(lines, render.Warm("The registries listed nothing. Check your network, then "+again, t))
			case len(page.late) > 0:
				lines = append(lines, render.Warm("These registries were too slow and were left out: "+strings.Join(page.late, ", ")+". "+again, t))
			}
			return lines
		},
		Status: func() string {
			if s.query != "" {
				return "Found for “" + s.query + "”"
			}
			if page.pages > 1 {
				return fmt.Sprintf("Page %d of %d", s.page, page.pages)
			}
			return ""
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			look := s.kit.Env.Theme.ID()
			if made.ok && made.answers == answers && made.gen == s.gen && made.at == s.page && made.query == s.query && made.source == s.source &&
				made.look == look {
				return made.cells
			}
			rows = rows[:0]
			for _, a := range acts() {
				rows = append(rows, hubRow{act: a})
			}
			for _, skill := range page.skills {
				rows = append(rows, hubRow{skill: skill})
			}
			if s.query == "" && int32(s.page) < page.pages {
				rows = append(rows, hubRow{step: 1})
			}
			if s.query == "" && s.page > 1 {
				rows = append(rows, hubRow{step: -1})
			}
			out := make([][]string, len(rows))
			for i, r := range rows {
				out[i] = s.hubCells(r, page.pages)
			}
			made.ok, made.answers, made.gen, made.at, made.query, made.source, made.look, made.cells = true, answers, s.gen, s.page, s.query,
				s.source, look, out
			return out
		},
		Group: func(i int) string {
			if rows[i].act != nil {
				return ""
			}
			return "Skills"
		},
		Words: func(i int) string {
			if skill := rows[i].skill; skill != nil {
				return strings.Join(skill.GetTags(), " ") + " " + skill.GetIdentifier() + " " + skill.GetDescription()
			}
			return ""
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			return s.hubDetail(rows[i])
		},
		Free: map[string]bool{"hub.add": true, "skills.search": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			others := []wm.Hint{{Action: "skills.search", Label: "search"}, {Action: "hub.add", Label: "install by name"}}
			if i < 0 || i >= len(rows) {
				return others
			}
			switch r := rows[i]; {
			case r.act != nil:
				return append([]wm.Hint{{Action: "hub.use", Label: r.act.verb}}, others...)
			case r.skill == nil:
				return append([]wm.Hint{{Action: "hub.use", Label: "show"}}, others...)
			case r.skill.GetInstalled():
				return append([]wm.Hint{{Action: "hub.use", Label: "read"}}, others...)
			}
			return append([]wm.Hint{{Action: "hub.use", Label: "install"}, {Action: "hub.edit", Label: "read"}}, others...)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := rows[i]; {
				case r.act != nil:
					return r.act.run(l)
				case r.step != 0:
					s.page += r.step
					return reload()
				case r.skill.GetInstalled():
					return s.inspectHub(cmp.Or(r.skill.GetIdentifier(), r.skill.GetName()), installed)
				default:
					return s.install(cmp.Or(r.skill.GetIdentifier(), r.skill.GetName()), "", "", installed)
				}
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if skill := rows[i].skill; skill != nil {
					return s.inspectHub(cmp.Or(skill.GetIdentifier(), skill.GetName()), installed)
				}
				return nil
			},
			"hub.add":       func(*cards.List, int) tea.Cmd { return s.installByName(installed) },
			"skills.search": func(*cards.List, int) tea.Cmd { return s.search(reload) },
			"hub.refresh":   func(*cards.List, int) tea.Cmd { return reload() },
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return tea.Batch(s.hub.Push(list), reload())
}

// Cells of a row of the skill hub: what the page does with its value, a skill with where it comes from, how far it is trusted and whether it
// is installed, or a step to another page
func (s *screen) hubCells(r hubRow, pages int32) []string {
	t := s.kit.Env.Theme
	switch {
	case r.act != nil && r.act.opens:
		return []string{r.act.title, render.Dim(t.Glyphs.Forward, t), r.act.value}
	case r.act != nil:
		return []string{r.act.title, "", r.act.value}
	case r.step > 0:
		return []string{"Next page", "", render.Dim(fmt.Sprintf("Page %d of %d", s.page+1, pages), t)}
	case r.step < 0:
		return []string{"Page before", "", render.Dim(fmt.Sprintf("Page %d of %d", s.page-1, pages), t)}
	}
	// Where it comes from by the registry's name, and how far it is trusted when that says more
	said := registry(r.skill.GetLabel())
	if trust := trustWords[r.skill.GetTrust()]; trust != "" && !strings.EqualFold(trust, said) {
		said += " · " + trust
	}
	if r.skill.GetInstalled() {
		return []string{r.skill.GetName(), "", render.Good("Installed", t) + render.Dim(" · "+said, t)}
	}
	return []string{r.skill.GetName(), "", render.Dim(said, t)}
}

// Lines under the skill hub about the row in hand: what a skill does and what its registry says of it
func (s *screen) hubDetail(r hubRow) []string {
	t := s.kit.Env.Theme
	switch {
	case r.act != nil:
		return []string{r.act.about}
	case r.skill == nil:
		return nil
	}
	it := r.skill
	lines := []string{described(it.GetDescription()), render.Dim("Identifier: "+it.GetIdentifier(), t)}
	if tags := it.GetTags(); len(tags) > 0 {
		lines = append(lines, render.Dim("Tags: "+strings.Join(tags, ", "), t))
	}
	for _, detail := range it.GetDetails() {
		lines = append(lines, render.Dim(detail, t))
	}
	return lines
}

// Searches the registries for words typed, in the registry the page shows; nothing typed browses every skill again
func (s *screen) search(reload func() tea.Cmd) tea.Cmd {
	field := cards.Field{ID: "query", Label: "Words", Value: s.query, Select: true,
		Help: "Words of a name, a description or a tag, such as pdf.\nLeave empty to browse every skill again."}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: "Search", Fields: []cards.Field{field}, Submit: "Search",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			s.query, s.page = strings.TrimSpace(values["query"]), 1
			return tea.Batch(s.hub.Close(form), reload())
		}})
	return s.hub.Push(form)
}

// Picks the registry the page lists and searches from the registries of the skill hub
func (s *screen) pickRegistry(reload func() tea.Cmd) tea.Cmd {
	return s.kit.PickFrom(s.hub, "Registry", []string{"Which registry of the skill hub to list and search."}, "choose", registries,
		cmp.Or(s.source, "all"), func(choice tui.Choice) tea.Cmd {
			s.source, s.page = choice.ID, 1
			if choice.ID == "all" {
				s.source = ""
			}
			return reload()
		})
}

// Asks for a skill by its name, identifier or address, and the folder among your skills it goes in, then installs it
func (s *screen) installByName(reload func() tea.Cmd) tea.Cmd {
	fields := []cards.Field{
		{ID: "skill", Label: "Skill", Required: true, Help: "A name, an identifier such as openai/skills/skill-creator, or the address of a SKILL.md."},
		{ID: "folder", Label: "Folder", Check: func(typed string) string {
			if typed = strings.TrimSpace(typed); typed != "" && !categoryName.MatchString(typed) {
				return "Use lower case letters, digits, -, _ and /, starting with a letter."
			}
			return ""
		}, Help: "The folder among your skills it goes in, such as research. Leave empty for the one its source gives."},
	}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: "Install by name", Fields: fields, Submit: "Install",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(s.hub.Close(form), s.install(strings.TrimSpace(values["skill"]), "", strings.TrimSpace(values["folder"]), reload))
		}})
	return s.hub.Push(form)
}

// One page of browsing, or the matches of a search, in every registry or the one named
func (s *screen) browse(scope *skillsv1.Scope, query, source string, page int) (found, error) {
	ctx := s.kit.Env.Ctx
	if query != "" {
		response, err := s.service.Search(ctx, &skillsv1.SearchRequest{Scope: scope, Query: query, Source: source, Limit: hubPage})
		return found{skills: response.GetSkills()}, err
	}
	stream, err := s.service.Browse(ctx, &skillsv1.BrowseRequest{Scope: scope, Page: int32(page), Size: hubPage, Screen: true, Source: source})
	if err != nil {
		return found{}, err
	}
	defer stream.Close()
	var out found
	outcome := tui.Stream(stream.Receive, func(response *skillsv1.BrowseResponse, _ *tui.Outcome) {
		if p := response.GetPage(); p != nil {
			out = found{skills: p.GetSkills(), pages: p.GetPages()}
			for _, late := range p.GetTimedOut() {
				out.late = append(out.late, registry(late))
			}
		}
	})
	return out, outcome.Err
}

// A skill of the hub read without installing it on a job page, its SKILL.md formatted, enter installing it
func (s *screen) inspectHub(identifier string, after func() tea.Cmd) tea.Cmd {
	request := &skillsv1.InspectRequest{Scope: s.scope(), Identifier: identifier}
	return s.kit.Job(s.hub, identifier, func(out tui.Output) tui.Outcome {
		out.Status("Reading " + identifier)
		stream, err := s.service.Inspect(s.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		final, err := receive(stream.Receive, said(out))
		if err != nil {
			return tui.Outcome{Err: err}
		}
		skill := final.GetSkill()
		if skill == nil {
			return tui.Outcome{Err: errors.New("No registry has " + identifier + ". Check the name, or search for it.")}
		}
		from := "From " + cmp.Or(registry(skill.GetLabel()), skill.GetSource()) + "."
		if trust := trustWords[skill.GetTrust()]; trust != "" {
			from += " " + trust + "."
		}
		out.Line(skill.GetName(), tui.ToneStep)
		out.Line(described(skill.GetDescription()), tui.TonePlain)
		out.Line(from, tui.TonePlain)
		out.Line("Identifier: "+skill.GetIdentifier(), tui.ToneDim)
		if tags := skill.GetTags(); len(tags) > 0 {
			out.Line("Tags: "+strings.Join(tags, ", "), tui.ToneDim)
		}
		for _, detail := range skill.GetDetails() {
			out.Line(detail, tui.ToneDim)
		}
		if preview := final.GetPreview(); preview != "" {
			out.Line("The start of its SKILL.md", tui.ToneStep)
			out.Markdown(preview)
		}
		outcome := tui.Outcome{Note: "Read " + skill.GetName() + ".", Info: true}
		if !skill.GetInstalled() {
			outcome.Next = &tui.Next{Label: "install", Run: func() tea.Cmd { return s.install(skill.GetIdentifier(), "", "", after) }}
		}
		return outcome
	}, nil)
}

// What /skills inspect shows: the installed skill of the name, else the hub's
func (s *screen) inspect(name string) tea.Cmd {
	request := &skillsv1.ShowRequest{Scope: s.scope(), Name: name}
	s.hub.Busy("Reading " + name + "…")
	return tui.Async(func() func() tea.Cmd {
		read, err := s.fetch(request)
		return func() tea.Cmd {
			s.hub.Quiet()
			if err == nil {
				return s.readPage(name, read)
			}
			if connect.CodeOf(err) != connect.CodeNotFound {
				return s.hub.Fail(tui.Reason(err))
			}
			return s.inspectHub(name, s.reload)
		}
	})
}

// What an install of the hub is asked: the skill, the name and folder it is given, and whether it goes over an installed copy, or past
// what the scan found as well
type wanted struct {
	identifier, name, category string
	reinstall, force           bool
}

// Fetches, quarantines and scans a skill on a job page, which then offers to install it; after runs once it is installed
func (s *screen) install(identifier, name, category string, after func() tea.Cmd) tea.Cmd {
	return s.stage(wanted{identifier: identifier, name: name, category: category}, after)
}

// Fetches and scans a skill on a job page as it is wanted, which then offers what the install leaves to do: a name to give, the skill to
// install, or the install to run again past what stopped it
func (s *screen) stage(w wanted, after func() tea.Cmd) tea.Cmd {
	request := &skillsv1.StageRequest{Scope: s.scope(), Identifier: w.identifier, Name: w.name, Category: w.category, Reinstall: w.reinstall,
		Force: w.force}
	var final *skillsv1.StageResponse
	return s.kit.Job(s.hub, "Install "+w.identifier, func(out tui.Output) tui.Outcome {
		out.Status("Fetching " + w.identifier)
		stream, err := s.service.Stage(s.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		if final, err = receive(stream.Receive, said(out)); err != nil {
			return tui.Outcome{Err: err}
		}
		return s.staged(out, w, final, after)
	}, func() tea.Cmd {
		switch final.GetOutcome() {
		case skillsv1.Outcome_OUTCOME_STAGED:
			id := final.GetPending().GetId()
			// The staged copy waits for the person's yes while the page of the skills shows. One staged once the page left the screen
			// is set aside at once, as the page closing set the others aside, and fetched and scanned again should the page show again
			if !s.hub.Shown() {
				s.discard(id)
				return nil
			}
			s.waiting[id] = true
		case skillsv1.Outcome_OUTCOME_INSTALLED:
			return after()
		}
		return nil
	})
}

// Name a skill at an address may be given: lower case letters, digits, - and _, from a letter
var skillName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Asks the name of a skill at an address that has none of its own, then installs it by that name
func (s *screen) askName(w wanted, pending *skillsv1.Pending, after func() tea.Cmd) tea.Cmd {
	field := cards.Field{Label: "Name", Check: func(typed string) string {
		if !skillName.MatchString(strings.TrimSpace(typed)) {
			return "Use lower case letters, digits, - and _, starting with a letter."
		}
		return ""
	}, Help: "The skill at " + pending.GetUrl() + " has no name of its own. Give it one, such as pdf-tools."}
	return s.kit.Ask(s.hub, "Name the skill", field, "Install", func(name string) tea.Cmd {
		w.name = name
		return s.stage(w, after)
	})
}

// What a staged install says and leaves the person as its job ends, said on its page: a name to give, a skill to install, its result, or
// the install to run again past what stopped it when that can
func (s *screen) staged(out tui.Output, w wanted, final *skillsv1.StageResponse, after func() tea.Cmd) tui.Outcome {
	pending := final.GetPending()
	switch final.GetOutcome() {
	case skillsv1.Outcome_OUTCOME_NEEDS_NAME:
		return tui.Outcome{Note: "The skill at " + pending.GetUrl() + " has no name of its own, so it needs one before it is installed.", Info: true,
			Next: &tui.Next{Label: "name", Run: func() tea.Cmd { return s.askName(w, pending, after) }}}
	case skillsv1.Outcome_OUTCOME_STAGED:
		where := pending.GetCategory()
		if where != "" {
			where += "/"
		}
		if pending.GetOfficial() {
			out.Line("An official skill", tui.ToneStep)
			out.Line("icebath makes this skill and ships it, off until you install it.", tui.ToneNote)
			out.Line("Installing copies it to your skills folder, where the agent can use it.", tui.TonePlain)
		} else {
			out.Line("Before you install", tui.ToneStep)
			out.Line("This skill comes from someone other than icebath.", tui.ToneWarn)
			out.Line("A skill can tell the agent what to do, and can hold commands and scripts. The scan above looks for danger, but read its "+
				"files before you use it.", tui.TonePlain)
		}
		if pending.GetAskCategory() {
			out.Line("You pick the folder among your skills it goes in as you install it.", tui.TonePlain)
		} else {
			out.Line(fmt.Sprintf("Its files go in %s/%s%s/.", pending.GetSkillsDir(), where, pending.GetName()), tui.TonePlain)
		}
		return tui.Outcome{Note: "Read the scan before you install " + pending.GetName() + ".", Info: true,
			Next: &tui.Next{Label: "install", Run: func() tea.Cmd { return s.commit(w, pending, after) }}}
	case skillsv1.Outcome_OUTCOME_INSTALLED:
		return tui.Outcome{Note: "Installed " + w.identifier + "."}
	case skillsv1.Outcome_OUTCOME_FAILED:
		outcome := tui.Outcome{Problems: true, Note: w.identifier + " was not installed. The lines above say why."}
		if final.GetForceable() {
			forced := w
			forced.force = true
			outcome.Next = &tui.Next{Label: "install anyway", Question: &cards.Question{
				Text: "Install " + w.identifier + " anyway? The scan found risks in it, listed above.", Verb: "Install"},
				Run: func() tea.Cmd { return s.stage(forced, after) }}
		}
		return outcome
	}
	outcome := tui.Outcome{Note: "Nothing to install. " + w.identifier + " is installed already.", Info: true}
	if final.GetForceable() {
		again := w
		again.reinstall = true
		outcome.Next = &tui.Next{Label: "reinstall", Question: &cards.Question{
			Text: "Install " + w.identifier + " again? A fresh copy replaces the one you have, once its scan lets it.", Verb: "Install"},
			Run: func() tea.Cmd { return s.stage(again, after) }}
	}
	return outcome
}

// Installs a staged skill on a job page, picking its folder among your skills first when it is a skill at an address. A staged copy set
// aside since, as the page of the skills left the screen, is fetched and scanned again first
func (s *screen) commit(w wanted, pending *skillsv1.Pending, after func() tea.Cmd) tea.Cmd {
	id := pending.GetId()
	do := func(category string) tea.Cmd {
		if !s.waiting[id] {
			return s.stage(w, after)
		}
		delete(s.waiting, id)
		request := &skillsv1.CommitRequest{Scope: s.scope(), Id: id, Category: category}
		installed := false
		return s.kit.Job(s.hub, "Install "+pending.GetName(), func(out tui.Output) tui.Outcome {
			out.Status("Installing " + pending.GetName())
			stream, err := s.service.Commit(s.kit.Env.Ctx, request)
			if err != nil {
				return tui.Outcome{Err: err}
			}
			defer stream.Close()
			final, err := receive(stream.Receive, said(out))
			if err != nil {
				return tui.Outcome{Err: err}
			}
			if installed = final.GetOutcome() == skillsv1.Outcome_OUTCOME_INSTALLED; installed {
				return tui.Outcome{Note: "Installed " + pending.GetName() + "."}
			}
			return tui.Outcome{Problems: true, Note: pending.GetName() + " was not installed. The lines above say why."}
		}, func() tea.Cmd {
			if installed {
				return after()
			}
			return nil
		})
	}
	if !s.waiting[id] || !pending.GetAskCategory() {
		return do("")
	}
	return s.pickCategory(pending, do)
}

// Picks the folder among your skills a skill goes in: one you have, the top of the skills folder, or a new one typed
func (s *screen) pickCategory(pending *skillsv1.Pending, done func(category string) tea.Cmd) tea.Cmd {
	const fresh = "\x00new"
	choices := []tui.Choice{{ID: "", Title: "No folder", Detail: "At the top of your skills folder", Verb: "Install"}}
	for _, category := range pending.GetCategories() {
		choices = append(choices, tui.Choice{ID: category, Title: category, Verb: "Install"})
	}
	choices = append(choices, tui.Choice{ID: fresh, Title: "A new folder", Detail: "One you name"})
	intro := []string{"The folder among your skills that " + pending.GetName() + " goes in."}
	return s.kit.PickFrom(s.hub, "Folder", intro, "choose", choices, pending.GetCategory(), func(choice tui.Choice) tea.Cmd {
		if choice.ID != fresh {
			return done(choice.ID)
		}
		field := cards.Field{Label: "Folder", Check: func(typed string) string {
			if !categoryName.MatchString(strings.TrimSpace(typed)) {
				return "Use lower case letters, digits, -, _ and /, starting with a letter."
			}
			return ""
		}, Help: "The name of the new folder, such as research."}
		return s.kit.Ask(s.hub, "A new folder", field, "Install", func(name string) tea.Cmd { return done(name) })
	})
}

// Name of a folder among the skills
var categoryName = regexp.MustCompile(`^[a-z][a-z0-9_/-]*$`)

// Sets aside the installs left waiting as the page leaves the screen
func (s *screen) discardWaiting() tea.Cmd {
	s.discard(slices.Collect(maps.Keys(s.waiting))...)
	clear(s.waiting)
	return nil
}

// Drops installs staged for this page's profile, off the UI loop; one the server no longer holds is gone already, and the server drops what
// is left waiting too long by itself
func (s *screen) discard(ids ...string) {
	if len(ids) == 0 {
		return
	}
	scope, ctx := s.scope(), s.kit.Env.Ctx
	go func() {
		for _, id := range ids {
			s.service.Discard(ctx, &skillsv1.DiscardRequest{Scope: scope, Id: id})
		}
	}()
}
