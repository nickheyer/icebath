package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// neverFired warns when an event is not emitted by this build.
const neverFired = "Nothing in this build fires this event, so hooks on it will not run."

// point returns metadata for the named event, or nil if unknown.
func (p *page) point(name string) *hooksv1.Point {
	for _, point := range p.listing.GetDescribed() {
		if point.GetName() == name {
			return point
		}
	}
	return nil
}

// firedLines lists where in this build the event is emitted.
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

// pointLines formats trigger sites, sample input, and response actions for an event page.
func (p *page) pointLines(event string) []string {
	t := p.kit.Env.Theme
	described := p.point(event)
	var input []string
	if example := strings.TrimRight(described.GetExample(), "\n"); example != "" {
		input = strings.Split(render.Untab(example), "\n")
	}
	answers := []string{render.Dim("None. This event is informational only; icebath ignores hook output.", t)}
	if len(described.GetAnswers()) > 0 {
		answers = append([]string{"Hooks respond by printing JSON to standard output."}, described.GetAnswers()...)
	}
	return render.Blocks([]string{render.Dim(strs.Full(shellconfig.PointOf(event).About), t)}, render.Section("Trigger", p.firedLines(event), t),
		render.Section("Hook input", input, t), render.Section("Response actions", answers, t))
}

// pointPage opens the event reference page.
func (p *page) pointPage(event string) tea.Cmd {
	return p.showPage(shellconfig.PointOf(event).Title, Screen+":event:"+event, p.pointLines(event))
}

// unfiredLines formats a warning for events not emitted by this build.
func (p *page) unfiredLines(events []string) []string {
	if text := unfiredText(events); text != "" {
		return []string{render.Warm(text, p.kit.Env.Theme)}
	}
	return nil
}

// unfiredText formats a plain warning when events are never emitted.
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
	return "Nothing in this build fires " + strs.And(titles) + ", so this hook will not run for " + them + "."
}
