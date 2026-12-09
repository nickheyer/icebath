package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// neverFired is the warning for a hook, a hook folder or a webhook set on an event that nothing in this icebath fires
const neverFired = "Nothing in this icebath fires it, so a hook set on it never runs."

// point returns how the server describes the named event: what a hook for the event reads, what a hook answer may do and what fires the
// event. It returns nil when the listing does not describe the event.
func (p *page) point(name string) *hooksv1.Point {
	for _, point := range p.listing.GetDescribed() {
		if point.GetName() == name {
			return point
		}
	}
	return nil
}

// firedLines returns one sentence for each place in this icebath that fires the event, or the neverFired warning when nothing fires the
// event.
func (p *page) firedLines(event string) []string {
	t := p.kit.Env.Theme
	sites := p.point(event).GetSites()
	if len(sites) == 0 {
		return []string{render.Warm(neverFired, t)}
	}
	lines := make([]string, 0, len(sites))
	for _, site := range sites {
		lines = append(lines, strs.Capital(site.GetBy())+" "+strs.Lower(site.GetWhen())+".")
	}
	return lines
}

// pointLines returns the page about an event that hooks run on: what it is, then sections for what fires it here, what a hook receives on
// its input, and what a hook's printed answer can do.
func (p *page) pointLines(event string) []string {
	t := p.kit.Env.Theme
	described := p.point(event)
	var input []string
	if example := strings.TrimRight(described.GetExample(), "\n"); example != "" {
		input = strings.Split(render.Untab(example), "\n")
	}
	answers := []string{render.Dim("None. The event only reports what happened, and icebath ignores what a hook prints.", t)}
	if len(described.GetAnswers()) > 0 {
		answers = append([]string{"A hook answers by printing JSON on its output."}, described.GetAnswers()...)
	}
	return render.Blocks([]string{render.Dim(strs.Full(shellconfig.PointOf(event).About), t)}, render.Section("Trigger", p.firedLines(event), t),
		render.Section("Hook input", input, t), render.Section("Response actions", answers, t))
}

// pointPage opens the page about an event over the current page
func (p *page) pointPage(event string) tea.Cmd {
	return p.showPage(shellconfig.PointOf(event).Title, Screen+":event:"+event, p.pointLines(event))
}

// unfiredLines returns the warning, in the warm color, that nothing in this icebath fires some events that a hook folder or a webhook
// listens for. It returns nothing when every event fires.
func (p *page) unfiredLines(events []string) []string {
	if text := unfiredText(events); text != "" {
		return []string{render.Warm(text, p.kit.Env.Theme)}
	}
	return nil
}

// unfiredText returns the plain warning that nothing in this icebath fires the events, and empty text when there are no events.
func unfiredText(events []string) string {
	if len(events) == 0 {
		return ""
	}
	titles := make([]string, len(events))
	for i, event := range events {
		titles[i] = shellconfig.PointOf(event).Title
	}
	them := "them"
	if len(events) == 1 {
		them = "it"
	}
	return "Nothing in this icebath fires " + strs.And(titles) + ", so it never runs for " + them + "."
}
