package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Said of a hook, a hook folder or a webhook set on an event nothing fires
const neverFired = "Nothing in this icebath fires it, so a hook set on it never runs."

// The event of the name as the server describes it: what a hook of it reads, what its answer may do and what fires it; nil for one the
// listing does not describe
func (p *page) point(name string) *hooksv1.Point {
	for _, point := range p.listing.GetDescribed() {
		if point.GetName() == name {
			return point
		}
	}
	return nil
}

// What fires an event here, each place a sentence; the warning that nothing does for one nothing fires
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

// Lines telling a person of an event a hook runs on: what it is, what fires it here, what a hook of it reads on its input, and what the
// answer a hook prints may do there
func (p *page) pointLines(event string) []string {
	t := p.kit.Env.Theme
	described := p.point(event)
	lines := []string{render.Dim(strs.Full(shellconfig.PointOf(event).About), t), "", render.Heading("What fires it", t)}
	lines = append(lines, p.firedLines(event)...)
	if example := strings.TrimRight(described.GetExample(), "\n"); example != "" {
		lines = append(lines, "", render.Heading("What a hook reads on its input", t))
		lines = append(lines, strings.Split(example, "\n")...)
	}
	lines = append(lines, "", render.Heading("What its answer may do", t))
	if len(described.GetAnswers()) == 0 {
		return append(lines, render.Dim("Nothing: the event only tells what happened, and what a hook prints is not read.", t))
	}
	lines = append(lines, "A hook answers by printing JSON on its output.")
	return append(lines, described.GetAnswers()...)
}

// Opens the page telling of an event over the page it was asked on
func (p *page) pointPage(event string) tea.Cmd {
	return p.showPage(shellconfig.PointOf(event).Title, Screen+":event:"+event, p.pointLines(event))
}

// Events of the names that nothing fires here as a warning of a hook folder or a webhook set on them, nothing for none
func (p *page) unfiredLines(events []string) []string {
	if len(events) == 0 {
		return nil
	}
	titles := make([]string, len(events))
	for i, event := range events {
		titles[i] = shellconfig.PointOf(event).Title
	}
	them := "them"
	if len(events) == 1 {
		them = "it"
	}
	return []string{render.Warm("Nothing in this icebath fires "+strs.And(titles)+", so it never runs for "+them+".", p.kit.Env.Theme)}
}
