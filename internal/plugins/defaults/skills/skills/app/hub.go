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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Skills per skill hub page
const hubPage = 50

// Registries the skill hub searches, by the name the service takes, every one of them first
var registries = []tui.Choice{
	{ID: "all", Title: "All", Detail: "Every registry, official skills first"},
	{ID: "official", Title: "Official", Detail: "Skills made by icebath"},
	{ID: "skills-sh", Title: "skills.sh"}, {ID: "well-known", Title: "Well-known sites"}, {ID: "github", Title: "GitHub", Detail: "Your sources too"},
	{ID: "clawhub", Title: "ClawHub"}, {ID: "lobehub", Title: "LobeHub"}, {ID: "browse-sh", Title: "browse.sh"}, {ID: "nvidia", Title: "NVIDIA"},
	{ID: "openai", Title: "OpenAI"}, {ID: "anthropic", Title: "Anthropic"}, {ID: "huggingface", Title: "Hugging Face"},
	{ID: "voltagent", Title: "VoltAgent"}, {ID: "gstack", Title: "gstack"}, {ID: "minimax", Title: "MiniMax"},
	{ID: "weights & biases", Title: "Weights & Biases"}, {ID: "qdrant", Title: "Qdrant"}, {ID: "pinecone", Title: "Pinecone"},
}

// Registry title, or the registry name safe to draw when the page does not know it. A skill from a GitHub repository the hub knows carries
// its provider's label in the hub's own spelling, which may differ in case from the registry ID, so the match ignores case
func registry(id string) string {
	for _, r := range registries {
		if strings.EqualFold(r.ID, id) {
			return r.Title
		}
	}
	return plain(id)
}

// One skill hub page: what a browse or a search found, and the registries that were too slow
type found struct {
	skills []*skillsv1.HubSkill
	pages  int32
	late   []string
}

// Skill hub row: a skill, something the page does, or a step to the next or the previous page
type hubRow struct {
	skill *skillsv1.HubSkill
	act   *act
	step  int
}

// findSkills opens the skill hub: search, the registry to search, install by name and update your skills, then each registry skill a page
// at a time, or the search results. Enter installs the selected skill, or reads it when it is already installed
func (s *screen) findSkills() tea.Cmd {
	var (
		page found
		list *cards.List
		rows []hubRow
		// Readings asked for and readings shown. Only the latest reading asked for is shown, so a page asked for before another can't come
		// after it
		asked, answers int
		// Cells as last made and the inputs they were made from: the registry readings shown, the skills reading, the page, the search, the
		// registry and the theme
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
			s.hub.Busy("Searching the skill registries...")
		} else {
			s.hub.Busy("Reading the skill registries...")
		}
		asked++
		scope, query, source, at, mine := s.scope(), s.query, s.source, s.page, asked
		return tui.Async(func() func() tea.Cmd {
			got, err := s.browse(scope, query, source, at)
			return func() tea.Cmd {
				if mine != asked {
					return nil
				}
				// A note shown since, like an install result, stays on screen
				if s.hub.Waiting() {
					s.hub.Quiet()
				}
				if err == nil {
					page = got
				}
				answers++
				if list != nil {
					list.Refresh()
				}
				// The read's outcome is raised once as a toast: its failure, a search or a listing without any skills, or the registries
				// that were too slow and were left out.
				switch {
				case err != nil:
					return s.hub.Fail(lang.Reason(err))
				case len(page.skills) == 0 && query != "":
					return s.hub.Say("Nothing in the registries matches “"+query+"”.", cards.NoteInfo)
				case len(page.skills) == 0:
					return s.hub.Fail("The registries did not list any skills. Check your network and try again.")
				case len(page.late) > 0:
					return s.hub.Say("Registries left out because they were too slow: "+strings.Join(page.late, ", ")+".", cards.NoteInfo)
				}
				return nil
			}
		})
	}
	// Once a skill is installed, the registries are read again for what they mark as installed, and your skills are read again for what
	// the page and the pages under it show about them
	installed := func() tea.Cmd { return tea.Batch(reload(), s.reload()) }
	t := s.kit.Env.Theme
	// The Updates row covers the skills installed from the hub. It shows even when there are none, for install records that outlived their
	// folder
	acts := func() []*act {
		return []*act{
			{title: "Search", value: s.query, about: "Searches the registries by name, description and tags.", verb: "search", opens: true,
				run: func(*cards.List) tea.Cmd { return s.search(reload) }},
			{title: "Registry", value: registry(cmp.Or(s.source, "all")), about: "The skill hub registry that the page lists and searches.",
				verb: "change", run: func(*cards.List) tea.Cmd { return s.pickRegistry(reload) }},
			{title: "Install by name", about: "Install a skill by its name, identifier or address.", verb: "install", opens: true,
				run: func(*cards.List) tea.Cmd { return s.installByName(installed) }},
			{title: "Updates", value: strs.Count(len(s.hubSkills()), "skill"), about: "Whether your skills from the hub have newer versions, and getting them.",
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
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(rows) || rows[i].skill == nil {
				return nil
			}
			return hubFacts(rows[i].skill.GetIdentifier(), rows[i].skill.GetTags())
		},
		Free: map[string]bool{"hub.add": true, "skills.search": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			others := []wm.Hint{{Action: "skills.search", Label: "search"}, {Action: "hub.add", Label: "install"}}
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

// Cells for a skill hub row: an action with its value, a skill with its source registry, its trust level and whether it is installed, or
// a step to another page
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
		return []string{plain(r.skill.GetName()), "", render.Good("Installed", t) + render.Dim(" · "+said, t)}
	}
	return []string{plain(r.skill.GetName()), "", render.Dim(said, t)}
}

// hubFacts returns a hub skill's identifier and tags as labeled values, the same on the hub list and on the install job. A registry wrote
// them, so each reads safe to draw.
func hubFacts(identifier string, tags []string) []render.Fact {
	return []render.Fact{{Label: "Identifier", Value: plain(identifier)}, {Label: "Tags", Value: strings.Join(plainAll(tags), ", ")}}
}

// hubDetail returns the lines under the skill hub about the selected row: what a skill does and what its registry says about it. Its
// identifier and tags follow as facts.
func (s *screen) hubDetail(r hubRow) []string {
	t := s.kit.Env.Theme
	switch {
	case r.act != nil:
		return []string{r.act.about}
	case r.skill == nil:
		return nil
	}
	it := r.skill
	var details []string
	for _, detail := range it.GetDetails() {
		details = append(details, render.Dim(drawable(detail), t))
	}
	return render.Blocks([]string{described(it.GetDescription())}, details)
}

// Searches the registries for words typed, in the registry the page shows. Nothing typed browses every skill again
func (s *screen) search(reload func() tea.Cmd) tea.Cmd {
	field := cards.Field{ID: "query", Label: "Words", Value: s.query, Select: true, Help: "Words from a name, a description or a tag."}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: "Search", Fields: []cards.Field{field}, Submit: "Search",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			s.query, s.page = strings.TrimSpace(values["query"]), 1
			return tea.Batch(s.hub.Close(form), reload())
		}})
	return s.hub.Push(form)
}

// Picks the skill hub registry the page lists and searches
func (s *screen) pickRegistry(reload func() tea.Cmd) tea.Cmd {
	return s.kit.PickFrom(s.hub, "Registry", []string{"Pick the skill hub registry to list and search."}, "choose", registries,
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
		{ID: "skill", Label: "Skill", Required: true, Help: "A name, an identifier, or a SKILL.md address."},
		{ID: "folder", Label: "Folder", Check: func(typed string) string {
			if typed = strings.TrimSpace(typed); typed != "" && !categoryName.MatchString(typed) {
				return "lower case letters, digits, -, _ and /"
			}
			return ""
		}, Help: "The folder among your skills it goes in."},
	}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: "Install by name", Fields: fields, Submit: "Install",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(s.hub.Close(form), s.install(strings.TrimSpace(values["skill"]), "", strings.TrimSpace(values["folder"]), reload))
		}})
	return s.hub.Push(form)
}

// One page of browse results, or the search matches, in every registry or in the named registry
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

// Reads a hub skill on a job page without installing it, with its SKILL.md formatted and enter installing it
func (s *screen) inspectHub(identifier string, after func() tea.Cmd) tea.Cmd {
	request := &skillsv1.InspectRequest{Scope: s.scope(), Identifier: identifier}
	return s.kit.Job(s.hub, plain(identifier), func(out tui.Output) tui.Outcome {
		out.Status("Reading " + plain(identifier))
		stream, err := s.service.Inspect(s.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		final, err := receive(stream.Receive, said(out))
		if err != nil {
			return tui.Outcome{Err: err}
		}
		return s.inspected(out, identifier, final, after)
	}, nil)
}

// inspected shows what a registry has for a hub skill on its job page: its name, what it does, where it comes from, what the registry says
// about it, its identifier and tags, and the start of its SKILL.md, then offers to install it. A registry wrote every one of these words, so
// each is made safe to draw, the SKILL.md before it is read as markdown
func (s *screen) inspected(out tui.Output, identifier string, final *skillsv1.InspectResponse, after func() tea.Cmd) tui.Outcome {
	skill := final.GetSkill()
	if skill == nil {
		return tui.Outcome{Err: errors.New("No registry has " + plain(identifier) + ". Check the name, or search for it.")}
	}
	from := "From " + cmp.Or(registry(skill.GetLabel()), plain(skill.GetSource())) + "."
	if trust := trustWords[skill.GetTrust()]; trust != "" {
		from += " " + trust + "."
	}
	out.Line(plain(skill.GetName()), tui.ToneStep)
	out.Line(described(skill.GetDescription()), tui.TonePlain)
	out.Line(from, tui.TonePlain)
	for _, detail := range skill.GetDetails() {
		out.Line(drawable(detail), tui.ToneDim)
	}
	out.Facts(hubFacts(skill.GetIdentifier(), skill.GetTags()))
	if preview := drawable(final.GetPreview()); preview != "" {
		out.Line("The start of its SKILL.md", tui.ToneStep)
		out.Markdown(preview)
	}
	outcome := tui.Outcome{Note: "Read " + plain(skill.GetName()) + ".", Info: true}
	if !skill.GetInstalled() {
		outcome.Next = &tui.Next{Label: "install", Run: func() tea.Cmd { return s.install(skill.GetIdentifier(), "", "", after) }}
	}
	return outcome
}

// Shows the installed skill with the given name for /skills inspect, and the hub skill when none is installed
func (s *screen) inspect(name string) tea.Cmd {
	request := &skillsv1.ShowRequest{Scope: s.scope(), Name: name}
	s.hub.Busy("Reading " + plain(name) + "...")
	return tui.Async(func() func() tea.Cmd {
		read, err := s.fetch(request)
		return func() tea.Cmd {
			s.hub.Quiet()
			if err == nil {
				return s.readPage(name, read)
			}
			if connect.CodeOf(err) != connect.CodeNotFound {
				return s.hub.Fail(lang.Reason(err))
			}
			return s.inspectHub(name, s.reload)
		}
	})
}

// A hub install request: the skill, the name and folder to give it, whether it replaces an installed copy, and whether it goes past what
// the scan found
type wanted struct {
	identifier, name, category string
	reinstall, force           bool
}

// Fetches, quarantines and scans a skill on a job page, which then offers to install it. After runs once it is installed
func (s *screen) install(identifier, name, category string, after func() tea.Cmd) tea.Cmd {
	return s.stage(wanted{identifier: identifier, name: name, category: category}, after)
}

// Fetches and scans the wanted skill on a job page, which then offers what the install leaves to do: a name to give, the skill to
// install, or the install to run again past what stopped it
func (s *screen) stage(w wanted, after func() tea.Cmd) tea.Cmd {
	request := &skillsv1.StageRequest{Scope: s.scope(), Identifier: w.identifier, Name: w.name, Category: w.category, Reinstall: w.reinstall,
		Force: w.force}
	var final *skillsv1.StageResponse
	return s.kit.Job(s.hub, "Install "+plain(w.identifier), func(out tui.Output) tui.Outcome {
		out.Status("Fetching " + plain(w.identifier))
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
			// The staged copy waits for the user's yes while the Skills page shows. A copy staged after the page left the screen is
			// discarded at once, like the others were when the page closed, and is fetched and scanned again if the page shows again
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

// Allowed name for a skill installed from an address: lower case letters, digits, - and _, starting with a letter
var skillName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Asks the name of a skill at an address that has none of its own, then installs it by that name
func (s *screen) askName(w wanted, pending *skillsv1.Pending, after func() tea.Cmd) tea.Cmd {
	field := cards.Field{Label: "Name", Check: func(typed string) string {
		if !skillName.MatchString(strings.TrimSpace(typed)) {
			return "Use lower case letters, digits, - and _, starting with a letter."
		}
		return ""
	}, Help: "The skill at " + plain(pending.GetUrl()) + " doesn't have a name. Give it one."}
	return s.kit.Ask(s.hub, "Skill name", field, "Install", func(name string) tea.Cmd {
		w.name = name
		return s.stage(w, after)
	})
}

// The outcome a staged install shows on its page when its job ends: a name to give, a skill to install, its result, or the install to
// run again past what stopped it when that is allowed. The address, the skill, its name and its folders read safe to draw
func (s *screen) staged(out tui.Output, w wanted, final *skillsv1.StageResponse, after func() tea.Cmd) tui.Outcome {
	pending := final.GetPending()
	identifier, name := plain(w.identifier), plain(pending.GetName())
	switch final.GetOutcome() {
	case skillsv1.Outcome_OUTCOME_NEEDS_NAME:
		return tui.Outcome{Note: "The skill at " + plain(pending.GetUrl()) + " has no name. Give it a name to install it.", Info: true,
			Next: &tui.Next{Label: "name", Run: func() tea.Cmd { return s.askName(w, pending, after) }}}
	case skillsv1.Outcome_OUTCOME_STAGED:
		where := plain(pending.GetCategory())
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
			out.Line(fmt.Sprintf("Its files go in %s/%s%s/.", plain(pending.GetSkillsDir()), where, name), tui.TonePlain)
		}
		return tui.Outcome{Note: "Read the scan before you install " + name + ".", Info: true,
			Next: &tui.Next{Label: "install", Run: func() tea.Cmd { return s.commit(w, pending, after) }}}
	case skillsv1.Outcome_OUTCOME_INSTALLED:
		return tui.Outcome{Note: "Installed " + identifier + "."}
	case skillsv1.Outcome_OUTCOME_FAILED:
		outcome := tui.Outcome{Problems: true, Note: identifier + " was not installed. The lines above say why."}
		if final.GetForceable() {
			forced := w
			forced.force = true
			outcome.Next = &tui.Next{Label: "install anyway", Question: &cards.Question{
				Text: "Install " + identifier + " anyway? The scan found risks in it, listed above.", Verb: "Install"},
				Run: func() tea.Cmd { return s.stage(forced, after) }}
		}
		return outcome
	}
	outcome := tui.Outcome{Note: "Nothing to install. " + identifier + " is installed already.", Info: true}
	if final.GetForceable() {
		again := w
		again.reinstall = true
		outcome.Next = &tui.Next{Label: "reinstall", Question: &cards.Question{
			Text: "Install " + identifier + " again? A fresh copy replaces the one you have, once its scan lets it.", Verb: "Install"},
			Run: func() tea.Cmd { return s.stage(again, after) }}
	}
	return outcome
}

// Installs a staged skill on a job page, picking its folder among your skills first when it is a skill from an address. A staged copy
// that was discarded when the Skills page left the screen is fetched and scanned again first
func (s *screen) commit(w wanted, pending *skillsv1.Pending, after func() tea.Cmd) tea.Cmd {
	id := pending.GetId()
	do := func(category string) tea.Cmd {
		if !s.waiting[id] {
			return s.stage(w, after)
		}
		delete(s.waiting, id)
		request := &skillsv1.CommitRequest{Scope: s.scope(), Id: id, Category: category}
		installed, name := false, plain(pending.GetName())
		return s.kit.Job(s.hub, "Install "+name, func(out tui.Output) tui.Outcome {
			out.Status("Installing " + name)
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
				return tui.Outcome{Note: "Installed " + name + "."}
			}
			return tui.Outcome{Problems: true, Note: name + " was not installed. The lines above say why."}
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

// Picks the folder a skill is installed in: the skills folder itself, named by its path, a folder inside it, or a new one typed
func (s *screen) pickCategory(pending *skillsv1.Pending, done func(category string) tea.Cmd) tea.Cmd {
	intro := []string{"Folder to install " + plain(pending.GetName()) + " in."}
	return s.kit.PickFrom(s.hub, "Folder", intro, "choose", categoryChoices(pending), pending.GetCategory(), func(choice tui.Choice) tea.Cmd {
		if choice.ID != fresh {
			return done(choice.ID)
		}
		field := cards.Field{Label: "Folder", Check: func(typed string) string {
			if !categoryName.MatchString(strings.TrimSpace(typed)) {
				return "lower case letters, digits, -, _ and /"
			}
			return ""
		}}
		return s.kit.Ask(s.hub, "New folder", field, "Install", func(name string) tea.Cmd { return done(name) })
	})
}

// fresh is the choice ID that types a new folder to install a skill in
const fresh = "\x00new"

// categoryChoices returns the folders a staged skill can be installed in: the skills folder itself, named by its path, each folder inside
// it, then a new folder. The folders are the server's, shown safe to draw, and each choice keeps the folder as stored
func categoryChoices(pending *skillsv1.Pending) []tui.Choice {
	choices := []tui.Choice{{ID: "", Title: plain(pending.GetSkillsDir()), Verb: "Install"}}
	for _, category := range pending.GetCategories() {
		choices = append(choices, tui.Choice{ID: category, Title: plain(category), Verb: "Install"})
	}
	return append(choices, tui.Choice{ID: fresh, Title: "New folder"})
}

// Name of a folder among the skills
var categoryName = regexp.MustCompile(`^[a-z][a-z0-9_/-]*$`)

// Discards the installs left waiting when the page leaves the screen
func (s *screen) discardWaiting() tea.Cmd {
	s.discard(slices.Collect(maps.Keys(s.waiting))...)
	clear(s.waiting)
	return nil
}

// Drops installs staged for this page's profile, off the UI loop. Discarding an install the server already dropped is harmless, and the
// server also drops installs left waiting too long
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
