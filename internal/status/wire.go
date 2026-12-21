package status

import (
	"context"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

var depths = sync.OnceValue(func() map[statusv1.Depth]Depth {
	return map[statusv1.Depth]Depth{statusv1.Depth_DEPTH_UNSPECIFIED: Brief, statusv1.Depth_DEPTH_FULL: Full, statusv1.Depth_DEPTH_DEEP: Deep}
})

var marks = sync.OnceValue(func() map[Mark]statusv1.Mark {
	return map[Mark]statusv1.Mark{Plain: statusv1.Mark_MARK_UNSPECIFIED, Good: statusv1.Mark_MARK_GOOD, Off: statusv1.Mark_MARK_OFF,
		Warn: statusv1.Mark_MARK_WARN, Bad: statusv1.Mark_MARK_BAD}
})

// Asked returns the depth and form a report request asks for.
func Asked(request *statusv1.ReportRequest) (Depth, Form) {
	form := Ends
	if request.GetHidden() {
		form = Set
	}
	return depths()[request.GetDepth()], form
}

// Sectioned converts report sections to their messages with titles in the language said. Rows carry secrets already redacted.
func Sectioned(said *lang.Language, sections []Section) []*statusv1.Section {
	out := make([]*statusv1.Section, len(sections))
	for i, section := range sections {
		out[i] = &statusv1.Section{Name: section.Name, Title: said.Copy("report:"+section.Name+":title", section.Title),
			Rows: rowed(section.Rows), Window: section.Window, Order: int32(section.Order)}
	}
	return out
}

func rowed(in []Row) []*statusv1.Row {
	out := make([]*statusv1.Row, len(in))
	named := marks()
	for i, row := range in {
		out[i] = &statusv1.Row{Label: row.Label, Value: row.Value, Mark: named[row.Mark], Notes: row.Notes, Rows: rowed(row.Rows)}
	}
	return out
}

// WindowSections is what a window answers a StatusWindowService ask with: the window's own sections (Window) that request names,
// built in the profile settings cfg, with the counts of sections left out for being late or broken. The caller sets the ask's ID.
func (s *Status) WindowSections(ctx context.Context, cfg *config.Config, request *statusv1.ReportRequest) *statusv1.AnswerRequest {
	depth, form := Asked(request)
	report := s.Windowed(ctx, cfg, depth, form, request.GetSection())
	return &statusv1.AnswerRequest{Sections: Sectioned(lang.Of(ctx), report.Sections), Late: int32(report.Late), Broken: int32(report.Broken)}
}
