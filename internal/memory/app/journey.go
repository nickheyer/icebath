package app

import (
	"cmp"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The journey of one profile: what the agent learned, newest first, each thing opened to read, change or remove
type journeyPage struct {
	kit     *tui.Kit
	service memoryv1connect.MemoryServiceClient
	profile string
	hub     *cards.Hub
	root    *cards.List
	views   cards.Watched
	// The timeline of what happened, and its marks as made from the read they were made of
	chart    *cards.Chart
	marks    []render.Moment
	marked   uint64
	state    *memoryv1.JourneyResponse
	loaded   bool
	err      error
	markdown *render.Markdown
	// Kind the list shows alone, every kind when empty
	only string
	// Count of the reads of the journey asked for, the one whose answer was taken last, and the one the hub says it waits for, zero for
	// none
	asked, heard, told uint64
}

func (p *journeyPage) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.markdown = render.NewMarkdown()
	// What the list shows, made once for each read of the journey and each style, and again once the clock moves a node into another
	// stretch of time or another day: the nodes, the lines over them, their rows and headings, and as each is first asked for the words a
	// search reads of a node and the lines under it. The rows are handed back as the very rows while none of that changes, so a long
	// journey is neither dated, sorted into headings nor painted again as the list is drawn
	var (
		shown         []*memoryv1.Node
		said          []string
		cells         [][]string
		groups, words []string
		tails         [][]string
		made          uint64
		look          theme.ID
		until         time.Time
	)
	fresh := func() {
		now := time.Now()
		if cells != nil && made == p.heard && look == p.kit.Env.Theme.ID() && now.Before(until) {
			return
		}
		t := p.kit.Env.Theme
		shown = p.nodes()
		made, look, until, said = p.heard, t.ID(), turns(shown, now), p.intro()
		cells, groups = make([][]string, len(shown)), make([]string, len(shown))
		words, tails = make([]string, len(shown)), make([][]string, len(shown))
		for i, node := range shown {
			ties := ""
			if n := len(node.GetRelated()); n > 0 {
				ties = render.Dim(strs.Count(n, "tie"), t)
			}
			cells[i] = []string{render.When(node.GetWhen().AsTime()), kindTitle(node), node.GetName(), ties}
			groups[i] = period(node.GetWhen())
		}
	}
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Journey",
		Glyph:   t.Glyphs.Note,
		Key:     Journey,
		Context: journeyContext,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Search:  "Search what the agent learned",
		Intro: func() []string {
			fresh()
			return said
		},
		Columns: []render.Column{{}, {}, {Flex: 1}, {Right: true}},
		Rows: func() [][]string {
			fresh()
			return cells
		},
		Group: func(i int) string { return groups[i] },
		// In lower case already, which the search reads them in
		Words: func(i int) string {
			if words[i] == "" {
				node := shown[i]
				words[i] = strings.ToLower(node.GetDetail() + " " + node.GetCategory() + " " + strings.Join(node.GetRelated(), " "))
			}
			return words[i]
		},
		// The name of a skill its row could not show whole comes first, as an entry's whole text holds its own
		Detail: func(i int) []string {
			if tails[i] == nil {
				tails[i] = nodeDetail(shown[i], p.kit.Env.Theme)
			}
			if shown[i].GetKind() == memory.NodeSkill && p.root.Cut(i, 2) {
				return append([]string{shown[i].GetName()}, tails[i]...)
			}
			return tails[i]
		},
		Empty: func() string {
			return tui.Waiting(p.loaded, p.err, "Nothing yet. The agent's notes and the skills it writes or uses show here as it learns.")
		},
		Free: map[string]bool{"hub.refresh": true, "journey.timeline": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{{Action: "journey.timeline", Label: "timeline"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "read"}, {Action: "hub.edit", Label: "change"}, {Action: "hub.remove", Label: removeWord(shown[i])},
				{Action: "journey.timeline", Label: "timeline"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":          func(_ *cards.List, i int) tea.Cmd { return p.read(shown[i]) },
			"hub.edit":         func(_ *cards.List, i int) tea.Cmd { return p.edit(shown[i]) },
			"hub.remove":       func(l *cards.List, i int) tea.Cmd { return p.remove(l, shown[i], nil) },
			"hub.refresh":      func(*cards.List, int) tea.Cmd { return p.again() },
			"journey.timeline": func(*cards.List, int) tea.Cmd { return p.showTimeline() },
		},
	})
	p.root.ToggleDetail()
	p.chart = p.timeline()
	// The journey opens on its timeline, and on its list for a word that asks for the list or narrows it
	var first wm.Card = p.root
	switch word := strings.ToLower(strings.TrimSpace(target)); word {
	case "", "timeline":
		first = p.chart
	case "list":
	case "skills", memory.NodeSkill:
		p.only = memory.NodeSkill
	case "notes", memory.NodeMemory:
		p.only = memory.NodeMemory
	default:
		p.root.Filter(target)
	}
	hub, cmd := p.kit.Show(Journey, first)
	p.hub = hub
	p.views.Add(p.root)
	return tea.Batch(cmd, p.load())
}

// What the journey holds, and what most of the skills are about
func (p *journeyPage) intro() []string {
	t := p.kit.Env.Theme
	if p.state == nil {
		return []string{"What the agent learned and when: the skills it wrote or uses, and the entries of its notes."}
	}
	skills, notes := 0, 0
	for _, node := range p.state.GetNodes() {
		if node.GetKind() == memory.NodeSkill {
			skills++
		} else {
			notes++
		}
	}
	lines := []string{"What the agent learned and when: " + strs.Count(skills, "skill") + " and " + strs.Count(notes, "entry") +
		" of its notes, tied together in " + strs.Count(int(p.state.GetEdges()), "place") + "."}
	if categories := p.state.GetCategories(); len(categories) > 0 {
		var parts []string
		for _, category := range categories[:min(3, len(categories))] {
			parts = append(parts, category.GetName()+" ("+strconv.FormatInt(category.GetCount(), 10)+")")
		}
		lines = append(lines, render.Dim("Most skills are about "+strs.And(parts)+".", t))
	}
	switch p.only {
	case memory.NodeSkill:
		lines = append(lines, render.Dim("Showing the skills alone.", t))
	case memory.NodeMemory:
		lines = append(lines, render.Dim("Showing the notes alone.", t))
	}
	return lines
}

// Nodes the list shows, of the kind it is held to
func (p *journeyPage) nodes() []*memoryv1.Node {
	if !p.loaded || p.err != nil {
		return nil
	}
	var out []*memoryv1.Node
	for _, node := range p.state.GetNodes() {
		if p.only == "" || node.GetKind() == p.only {
			out = append(out, node)
		}
	}
	return out
}

// Reads the journey, then draws every list again. An answer that comes after the answer to a read asked later is dropped
func (p *journeyPage) load() tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Journey(p.kit.Env.Ctx, &memoryv1.JourneyRequest{Profile: p.profile})
		return func() tea.Cmd {
			// The note that says the journey is read again goes once it answers, a note saying what came of other work meanwhile kept
			if p.told > 0 && at >= p.told {
				p.told = 0
				if p.hub.Waiting() {
					p.hub.Quiet()
				}
			}
			if at <= p.heard {
				return nil
			}
			p.heard = at
			p.loaded, p.err = true, err
			if err == nil {
				p.state = response
			}
			p.views.Refresh()
			if err != nil && p.hub.Top() != p.root && p.hub.Top() != wm.Card(p.chart) {
				// The first view says why in place of its rows; a view over it has the reason under it
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Reads the journey again at the person's asking, the hub saying so until it answers
func (p *journeyPage) again() tea.Cmd {
	p.hub.Busy("Reading the journey again…")
	cmd := p.load()
	p.told = p.asked
	return cmd
}

// Kind of a node as the person reads it: a skill, or the file of an entry
func kindTitle(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "Skill"
	}
	return memory.Title(node.GetCategory())
}

// Word for taking a node away: a skill goes to the archive, an entry is removed
func removeWord(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "archive"
	}
	return "remove"
}

// Time the dates of the rows and their headings read the same until: the next midnight, or sooner the moment a node learned in the last
// week leaves it
func turns(nodes []*memoryv1.Node, now time.Time) time.Time {
	year, month, day := now.Date()
	until := time.Date(year, month, day+1, 0, 0, 0, 0, now.Location())
	for _, node := range nodes {
		if at := node.GetWhen().AsTime().Add(7 * 24 * time.Hour); at.After(now) && at.Before(until) {
			until = at
		}
	}
	return until
}

// Heading of the stretch of time a node was learned in
func period(at *timestamppb.Timestamp) string {
	if at == nil {
		return "Earlier"
	}
	local := at.AsTime().Local()
	now := time.Now()
	switch {
	case local.Year() == now.Year() && local.YearDay() == now.YearDay():
		return "Today"
	case now.Sub(local) < 7*24*time.Hour:
		return "This week"
	case local.Year() == now.Year() && local.Month() == now.Month():
		return "This month"
	}
	return "Earlier"
}

// Lines under a node: what it is, how it stands, what it is tied to and the file it lives in
func nodeDetail(node *memoryv1.Node, t theme.Theme) []string {
	lines := strings.Split(cmp.Or(node.GetDetail(), "No description."), "\n")
	if node.GetKind() == memory.NodeSkill {
		state := strs.Capital(cmp.Or(node.GetState(), "active")) + ", in " + node.GetCategory()
		if uses := node.GetUses(); uses > 0 {
			state += ", used " + strs.Count(int(uses), "time")
		}
		if node.GetPinned() {
			state += ", pinned"
		}
		lines = append(lines, render.Dim(state+".", t))
	}
	if related := node.GetRelated(); len(related) > 0 {
		lines = append(lines, render.Dim("Tied to "+strs.And(related)+".", t))
	}
	if path := node.GetPath(); path != "" {
		lines = append(lines, render.Dim("File: "+fsx.Tilde(path), t))
	}
	return lines
}

// Reads the whole of a node and shows it as a page: the skill's SKILL.md as it reads, or the entry
func (p *journeyPage) read(node *memoryv1.Node) tea.Cmd {
	p.hub.Busy("Reading…")
	return tui.Call(p.hub, func() (*memoryv1.NodeResponse, error) {
		return p.service.Node(p.kit.Env.Ctx, &memoryv1.NodeRequest{Profile: p.profile, Id: node.GetId()})
	}, func(response *memoryv1.NodeResponse) tea.Cmd {
		p.hub.Quiet()
		text := response.GetText()
		// The text as drawn, and the width and style a skill's markdown was drawn at, drawn again only once either changed
		width, look, rendered := 0, theme.ID{}, []string(nil)
		page := cards.NewPage(p.kit.Env, cards.PageSpec{
			Title:   node.GetName(),
			Key:     Journey + ":node",
			Context: cards.HubContext,
			Lines: func(w int) []string {
				switch {
				case !response.GetSkill() && rendered == nil:
					rendered = strings.Split(text, "\n")
				case response.GetSkill() && (rendered == nil || w != width || look != p.kit.Env.Theme.ID()):
					width, look = w, p.kit.Env.Theme.ID()
					rendered = p.markdown.Lines(text, w, p.kit.Env.Theme)
				}
				return rendered
			},
			Hints: func(*cards.Page) []wm.Hint {
				return []wm.Hint{{Action: "hub.edit", Label: "change"}, {Action: "hub.remove", Label: removeWord(node)}}
			},
			Actions: map[string]func(*cards.Page) tea.Cmd{
				"hub.edit":   func(page *cards.Page) tea.Cmd { return p.change(node, text, response.GetSkill(), page) },
				"hub.remove": func(page *cards.Page) tea.Cmd { return p.remove(page, node, page) },
			},
		})
		return p.hub.Push(page)
	})
}

// Changes a node: reads its whole text first, then opens it to edit
func (p *journeyPage) edit(node *memoryv1.Node) tea.Cmd {
	p.hub.Busy("Reading…")
	return tui.Call(p.hub, func() (*memoryv1.NodeResponse, error) {
		return p.service.Node(p.kit.Env.Ctx, &memoryv1.NodeRequest{Profile: p.profile, Id: node.GetId()})
	}, func(response *memoryv1.NodeResponse) tea.Cmd {
		p.hub.Quiet()
		return p.change(node, response.GetText(), response.GetSkill(), nil)
	})
}

// Opens the text of a node to change: a skill's SKILL.md in the person's editor, an entry in a field; saved once it is back, the page it
// was read on closed then when there is one
func (p *journeyPage) change(node *memoryv1.Node, text string, skill bool, page *cards.Page) tea.Cmd {
	save := func(edited string) tea.Cmd {
		return p.call("Saving…", func() (*memoryv1.ChangeResponse, error) {
			return p.service.EditNode(p.kit.Env.Ctx, &memoryv1.EditNodeRequest{Profile: p.profile, Id: node.GetId(), Text: edited})
		}, page)
	}
	if !skill {
		return p.kit.Ask(p.hub, "Change the entry", cards.Field{ID: "text", Label: "Entry", Value: text, Required: true,
			Help: "The new text. To drop the entry, remove it instead."}, "Save", save)
	}
	return tui.EditText(p.kit.Env.Ctx, node.GetName()+".md", text, func(edited string, err error) tea.Cmd {
		switch {
		case err != nil:
			return p.hub.Fail(tui.Reason(err))
		case edited == text:
			return p.hub.Done("Nothing changed.")
		}
		return save(edited)
	})
}

// What the hub says while a node goes
func removing(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "Archiving…"
	}
	return "Removing…"
}

// Where a question is asked before something goes: the list, or the page a node is read on
type asker interface {
	Confirm(q cards.Question, yes func() tea.Cmd)
}

// Asks before a node goes, then takes it away, the page it was read on closed then when there is one
func (p *journeyPage) remove(on asker, node *memoryv1.Node, page *cards.Page) tea.Cmd {
	text := "Remove “" + strs.Clip(node.GetName(), 60) + "” from " + memory.Title(node.GetCategory()) + "?"
	verb := "Remove"
	if node.GetKind() == memory.NodeSkill {
		text, verb = "Archive "+node.GetName()+"? You can restore it on the Curator screen.", "Archive"
	}
	on.Confirm(cards.Question{Text: text, Verb: verb, Deletes: node.GetKind() != memory.NodeSkill}, func() tea.Cmd {
		return p.call(removing(node), func() (*memoryv1.ChangeResponse, error) {
			return p.service.DeleteNode(p.kit.Env.Ctx, &memoryv1.NodeRequest{Profile: p.profile, Id: node.GetId()})
		}, page)
	})
	return nil
}

// Runs a change, says what became of it and reads the journey again, the page the node was read on closed when there is one
func (p *journeyPage) call(busy string, call func() (*memoryv1.ChangeResponse, error), page *cards.Page) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(response *memoryv1.ChangeResponse) tea.Cmd {
		var closing tea.Cmd
		if page != nil {
			closing = p.hub.Close(page)
		}
		return tea.Batch(closing, p.hub.Done(response.GetMessage()), p.load())
	})
}
