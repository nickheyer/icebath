package app

import (
	"cmp"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// journeyPage displays one profile's learned skills and notes, ordered newest first.
type journeyPage struct {
	kit     *tui.Kit
	service memoryv1connect.MemoryServiceClient
	profile string
	hub     *cards.Hub
	root    *cards.List
	views   cards.Watched
	// chart renders the event timeline; marks caches built moments for read generation marked.
	chart    *cards.Chart
	marks    []render.Moment
	marked   uint64
	state    *memoryv1.JourneyResponse
	loaded   bool
	err      error
	markdown *render.Markdown
	// only filters the list to one node kind, or shows all kinds when empty.
	only string
	// asked/heard track monotonic load requests; told tracks the request ID holding the refresh busy notice.
	asked, heard, told uint64
	// note is the active hub busy-notice ID cleared when told completes.
	note int
}

func (p *journeyPage) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.markdown = render.NewMarkdown()
	// Cache formatted list rows per read generation, theme, and date boundary to avoid recomputing on every redraw.
	var (
		shown         []*memoryv1.Node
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
		made, look, until = p.heard, t.ID(), turns(shown, now)
		cells, groups = make([][]string, len(shown)), make([]string, len(shown))
		words, tails = make([]string, len(shown)), make([][]string, len(shown))
		for i, node := range shown {
			ties := ""
			if n := len(node.GetRelated()); n > 0 {
				ties = render.Dim(strs.Count(n, "tie"), t)
			}
			cells[i] = []string{strs.When(node.GetWhen().AsTime()), kindTitle(node), node.GetName(), ties}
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
		Intro:   p.intro,
		Status:  p.status,
		Columns: []render.Column{{}, {}, {Flex: 1}, {Right: true}},
		Rows: func() [][]string {
			fresh()
			return cells
		},
		Group: func(i int) string { return groups[i] },
		// Pre-lowercased for case-insensitive search filtering.
		Words: func(i int) string {
			if words[i] == "" {
				node := shown[i]
				words[i] = strings.ToLower(node.GetDetail() + " " + node.GetCategory() + " " + strings.Join(node.GetRelated(), " "))
			}
			return words[i]
		},
		Detail: func(i int) []string {
			if tails[i] == nil {
				tails[i] = nodeDetail(shown[i])
			}
			return tails[i]
		},
		Facts: func(i int) []render.Fact { return nodeFacts(shown[i]) },
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "No skills or notes yet.") },
		Free:  map[string]bool{"hub.refresh": true, "journey.timeline": true},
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
	// Default to the timeline view unless the target argument selects the list or a filter.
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

// intro returns a constant header line across all states so row positions never shift.
func (p *journeyPage) intro() []string {
	return []string{"Skills and notes learned by the agent over time."}
}

// status formats the frame footer with item counts, top skill categories, and active filter.
func (p *journeyPage) status() string {
	if p.state == nil {
		return ""
	}
	skills, notes := 0, 0
	for _, node := range p.state.GetNodes() {
		if node.GetKind() == memory.NodeSkill {
			skills++
		} else {
			notes++
		}
	}
	parts := []string{strs.Count(skills, "skill"), strs.Count(notes, "note"), strs.Count(int(p.state.GetEdges()), "link")}
	if categories := p.state.GetCategories(); len(categories) > 0 {
		var top []string
		for _, category := range categories[:min(3, len(categories))] {
			top = append(top, category.GetName()+" ("+strconv.FormatInt(category.GetCount(), 10)+")")
		}
		parts = append(parts, "mostly "+strs.And(top))
	}
	switch p.only {
	case memory.NodeSkill:
		parts = append(parts, "Skills only")
	case memory.NodeMemory:
		parts = append(parts, "Notes only")
	}
	return strings.Join(parts, " · ")
}

// nodes returns the loaded nodes filtered by p.only.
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

// load fetches journey data asynchronously and ignores stale out-of-order responses.
func (p *journeyPage) load() tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Journey(p.kit.Env.Ctx, &memoryv1.JourneyRequest{Profile: p.profile})
		return func() tea.Cmd {
			// Clear the refresh notice once its request completes, preserving notices from newer actions.
			if p.told > 0 && at >= p.told {
				p.told = 0
				p.hub.Over(p.note)
			}
			if at <= p.heard {
				return nil
			}
			p.heard = at
			p.loaded, p.err = true, err
			if err == nil {
				p.state = response
			}
			p.refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// refresh invalidates cached chart renders and refreshes all tracked list views.
func (p *journeyPage) refresh() {
	cards.Stir()
	p.views.Refresh()
}

// again triggers a user-initiated journey refresh with a busy indicator.
func (p *journeyPage) again() tea.Cmd {
	p.note = p.hub.Busy("Refreshing journey...")
	cmd := p.load()
	p.told = p.asked
	return cmd
}

// kindTitle returns the display label for node ("Skill" or the target file title).
func kindTitle(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "Skill"
	}
	return memory.Title(node.GetCategory())
}

// removeWord returns the action label for removing node ("archive" for skills, "remove" for entries).
func removeWord(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "archive"
	}
	return "remove"
}

// turns returns the next time boundary when relative dates or group headings change (midnight or 7-day rollover).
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

// period returns the time-group heading for at.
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

// nodeDetail splits the node's detail text into display lines.
func nodeDetail(node *memoryv1.Node) []string {
	if detail := node.GetDetail(); detail != "" {
		return strings.Split(render.Untab(detail), "\n")
	}
	return nil
}

// nodeFacts builds the detail-pane metadata facts for node.
func nodeFacts(node *memoryv1.Node) []render.Fact {
	var facts []render.Fact
	if node.GetKind() == memory.NodeSkill {
		uses, pinned := "", ""
		if n := node.GetUses(); n > 0 {
			uses = strs.Number(float64(n))
		}
		if node.GetPinned() {
			pinned = "Yes"
		}
		facts = append(facts, render.Fact{Label: "State", Value: strs.Capital(cmp.Or(node.GetState(), "active"))},
			render.Fact{Label: "Category", Value: node.GetCategory()}, render.Fact{Label: "Uses", Value: uses},
			render.Fact{Label: "Pinned", Value: pinned})
	}
	return append(facts, render.Fact{Label: "Linked to", Value: strs.And(node.GetRelated())},
		render.Fact{Label: "File", Value: filepath.Clean(node.GetPath())})
}

// read loads a node's full text and pushes a detail page for it.
func (p *journeyPage) read(node *memoryv1.Node) tea.Cmd {
	p.hub.Busy("Reading...")
	return tui.Call(p.hub, func() (*memoryv1.NodeResponse, error) {
		return p.service.Node(p.kit.Env.Ctx, &memoryv1.NodeRequest{Profile: p.profile, Id: node.GetId()})
	}, func(response *memoryv1.NodeResponse) tea.Cmd {
		p.hub.Quiet()
		text := response.GetText()
		// Cache rendered text; re-render markdown when width or theme changes.
		width, look, rendered := 0, theme.ID{}, []string(nil)
		page := cards.NewPage(p.kit.Env, cards.PageSpec{
			Title:   node.GetName(),
			Key:     Journey + ":node",
			Context: cards.HubContext,
			Lines: func(w int) []string {
				switch {
				case !response.GetSkill() && rendered == nil:
					rendered = strings.Split(render.Untab(text), "\n")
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

// edit loads a node's full text and opens the appropriate editor.
func (p *journeyPage) edit(node *memoryv1.Node) tea.Cmd {
	p.hub.Busy("Reading...")
	return tui.Call(p.hub, func() (*memoryv1.NodeResponse, error) {
		return p.service.Node(p.kit.Env.Ctx, &memoryv1.NodeRequest{Profile: p.profile, Id: node.GetId()})
	}, func(response *memoryv1.NodeResponse) tea.Cmd {
		p.hub.Quiet()
		return p.change(node, response.GetText(), response.GetSkill(), nil)
	})
}

// change opens an external editor for skills or an inline field for note entries, closing page after saving if non-nil.
func (p *journeyPage) change(node *memoryv1.Node, text string, skill bool, page *cards.Page) tea.Cmd {
	save := func(edited string) tea.Cmd {
		return p.call("Saving...", func() (*memoryv1.ChangeResponse, error) {
			return p.service.EditNode(p.kit.Env.Ctx, &memoryv1.EditNodeRequest{Profile: p.profile, Id: node.GetId(), Text: edited})
		}, page)
	}
	if !skill {
		return p.kit.Ask(p.hub, "Edit entry", cards.Field{ID: "text", Label: "Entry", Value: text, Required: true,
			Help: "Updated entry text. To delete the entry, remove it instead."}, "Save", save)
	}
	return tui.EditText(p.kit.Env.Ctx, node.GetName()+".md", text, func(edited string, err error) tea.Cmd {
		switch {
		case err != nil:
			return p.hub.Fail(lang.Reason(err))
		case edited == text:
			return p.hub.Done("Nothing changed.")
		}
		return save(edited)
	})
}

// removing returns the busy indicator text while deleting or archiving node.
func removing(node *memoryv1.Node) string {
	if node.GetKind() == memory.NodeSkill {
		return "Archiving..."
	}
	return "Removing..."
}

// asker abstracts confirmation prompting across list and page cards.
type asker interface {
	Confirm(q cards.Question, yes func() tea.Cmd)
}

// remove prompts for confirmation before removing a note entry or archiving a skill.
func (p *journeyPage) remove(on asker, node *memoryv1.Node, page *cards.Page) tea.Cmd {
	text := "Remove “" + node.GetName() + "” from " + memory.Title(node.GetCategory()) + "?"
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

// call executes a mutation RPC, displays its status message, and refreshes the journey.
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
