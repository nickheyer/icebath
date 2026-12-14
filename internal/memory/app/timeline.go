package app

import (
	"image/color"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// journeyContext is the keymap context shared by the journey timeline and list views.
const journeyContext = "journey"

// happeningColor returns the theme color for a timeline event kind.
func happeningColor(kind string) func(t theme.Theme) color.Color {
	return func(t theme.Theme) color.Color {
		switch kind {
		case memory.Remembered:
			return t.Alive
		case memory.Learned:
			return t.Ice
		case memory.Changed:
			return t.Accent
		}
		return t.Pulse
	}
}

// timeline constructs the journey timeline chart grouped by adaptive time buckets.
func (p *journeyPage) timeline() *cards.Chart {
	var series []cards.ChartSeries
	for _, kind := range memory.Happenings() {
		series = append(series, cards.ChartSeries{Name: memory.HappeningTitle(kind), Color: happeningColor(kind)})
	}
	return cards.NewChart(p.kit.Env, cards.ChartSpec{
		Title:   "Journey",
		Glyph:   p.kit.Env.Theme.Glyphs.Note,
		Key:     Journey + ":timeline",
		Context: journeyContext,
		Shared:  []string{cards.HubContext},
		Series:  series,
		Moments: p.moments,
		Intro:   p.intro,
		Detail:  p.stretchLines,
		Facts:   p.stretchFacts,
		Empty:   func() string { return tui.Waiting(p.loaded, p.err, "No skills or notes yet.") },
		Primary: "hub.use",
		Actions: map[string]func(*cards.Chart, render.Stretch) tea.Cmd{
			"hub.use":      func(_ *cards.Chart, s render.Stretch) tea.Cmd { return p.openStretch(s) },
			"hub.refresh":  func(*cards.Chart, render.Stretch) tea.Cmd { return p.again() },
			"journey.list": func(*cards.Chart, render.Stretch) tea.Cmd { return p.showList() },
			"journey.play": func(c *cards.Chart, _ render.Stretch) tea.Cmd { return c.Play() },
		},
		Free: map[string]bool{"hub.refresh": true, "journey.list": true, "journey.play": true},
		Hints: func(_ *cards.Chart, s *render.Stretch) []wm.Hint {
			if s == nil {
				return []wm.Hint{{Action: "journey.list", Label: "list"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "journey.play", Label: "play"}, {Action: "journey.list", Label: "list"}}
		},
	})
}

// moments returns cached chart moments for dated journey events, rebuilding only when a newer read arrives.
func (p *journeyPage) moments() []render.Moment {
	if !p.loaded || p.err != nil {
		return nil
	}
	if p.marked == p.heard {
		return p.marks
	}
	kinds := memory.Happenings()
	var out []render.Moment
	for i, event := range p.state.GetEvents() {
		if event.GetAt() == nil {
			continue
		}
		out = append(out, render.Moment{At: event.GetAt().AsTime(), Series: slices.Index(kinds, event.GetKind()), Index: i})
	}
	p.marks, p.marked = out, p.heard
	return out
}

// eventsOf returns the journey events belonging to stretch s in chronological order.
func (p *journeyPage) eventsOf(s render.Stretch) []*memoryv1.JourneyEvent {
	events := p.state.GetEvents()
	var out []*memoryv1.JourneyEvent
	for _, m := range s.Moments {
		if m.Index >= 0 && m.Index < len(events) {
			out = append(out, events[m.Index])
		}
	}
	return out
}

// stretchLines summarizes event counts by kind for the highlighted timeline stretch.
func (p *journeyPage) stretchLines(s render.Stretch) []string {
	t := p.kit.Env.Theme
	var counts []string
	for i, kind := range memory.Happenings() {
		if i < len(s.Counts) && s.Counts[i] > 0 {
			counts = append(counts, strconv.Itoa(s.Counts[i])+" "+strings.ToLower(memory.HappeningTitle(kind)))
		}
	}
	return []string{render.Heading(s.Label, t), render.Dim(strs.Capital(strs.And(counts))+".", t)}
}

// stretchFacts lists each event and timestamp inside the highlighted timeline stretch.
func (p *journeyPage) stretchFacts(s render.Stretch) []render.Fact {
	t := p.kit.Env.Theme
	events := p.eventsOf(s)
	facts := make([]render.Fact, 0, len(events))
	for _, event := range events {
		facts = append(facts, render.Fact{Label: strs.When(event.GetAt().AsTime()), Value: event.GetName() + render.Dim(" · "+event.GetWhat(), t)})
	}
	return facts
}

// openStretch opens a list page showing all events in stretch s.
func (p *journeyPage) openStretch(s render.Stretch) tea.Cmd {
	stretchEvents := func() []*memoryv1.JourneyEvent {
		if !s.End.IsZero() {
			var out []*memoryv1.JourneyEvent
			for _, event := range p.state.GetEvents() {
				if event.GetAt() == nil {
					continue
				}
				at := event.GetAt().AsTime()
				if !at.Before(s.Start) && at.Before(s.End) {
					out = append(out, event)
				}
			}
			slices.SortStableFunc(out, func(a, b *memoryv1.JourneyEvent) int {
				return a.GetAt().AsTime().Compare(b.GetAt().AsTime())
			})
			return out
		}
		return p.eventsOf(s)
	}
	events := stretchEvents()
	if len(events) == 0 {
		return nil
	}
	t := p.kit.Env.Theme
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   s.Label,
		Glyph:   t.Glyphs.Note,
		Key:     Journey + ":stretch",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			events = stretchEvents()
			rows := make([][]string, len(events))
			for i, event := range events {
				rows[i] = []string{strs.When(event.GetAt().AsTime()), memory.HappeningTitle(event.GetKind()), event.GetName()}
			}
			return rows
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "No events in this period.") },
		Detail: func(i int) []string {
			if i < 0 || i >= len(events) {
				return nil
			}
			return []string{events[i].GetWhat(), render.Dim(events[i].GetAt().AsTime().Local().Format("Monday 2 January 2006, 15:04"), p.kit.Env.Theme)}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(events) || p.nodeOf(events[i]) == nil {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "read"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(events) {
					return nil
				}
				if node := p.nodeOf(events[i]); node != nil {
					return p.read(node)
				}
				return p.hub.Say(events[i].GetName()+" cannot be opened because the item no longer exists.", cards.NoteInfo)
			},
		},
	})
	list.ToggleDetail()
	p.views.Add(list)
	return p.hub.Push(list)
}

// nodeOf looks up event's current Node from the latest journey state, or returns nil if removed.
func (p *journeyPage) nodeOf(event *memoryv1.JourneyEvent) *memoryv1.Node {
	if event.GetNode() == "" {
		return nil
	}
	for _, node := range p.state.GetNodes() {
		if node.GetId() == event.GetNode() {
			return node
		}
	}
	return nil
}

// showList activates the journey list view, popping back if it is already on the stack.
func (p *journeyPage) showList() tea.Cmd {
	if p.hub.Holds(p.root) {
		return p.hub.PopTo(p.root)
	}
	return p.hub.Push(p.root)
}

// showTimeline activates the journey timeline view, popping back if it is already on the stack.
func (p *journeyPage) showTimeline() tea.Cmd {
	if p.hub.Holds(p.chart) {
		return p.hub.PopTo(p.chart)
	}
	return p.hub.Push(p.chart)
}
