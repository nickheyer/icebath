package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/extensions/manifests"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Level of a finding as the service says it
var levels = map[manifests.Level]extensionsv1.FindingLevel{manifests.Noted: extensionsv1.FindingLevel_FINDING_LEVEL_NOTED,
	manifests.Warned: extensionsv1.FindingLevel_FINDING_LEVEL_WARNED, manifests.Refused: extensionsv1.FindingLevel_FINDING_LEVEL_REFUSED}

func (s *service) Validate(ctx context.Context, request *extensionsv1.ValidateRequest) (*extensionsv1.ValidateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	r, err := s.host.Validate(ctx, cfg, request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	out := &extensionsv1.ValidateResponse{Path: r.Path, Pack: r.Pack, Name: r.Name, Title: r.Title, Allows: r.Allows, Refused: r.Refused()}
	for _, noun := range slices.Sorted(maps.Keys(r.Registered)) {
		out.Registered = append(out.Registered, &extensionsv1.Registered{Noun: noun, Names: r.Registered[noun]})
	}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, &extensionsv1.Finding{File: f.File, Line: int32(f.Line), Level: levels[f.Level], Text: f.Text})
	}
	return out, nil
}

// Marks of the levels of findings in a report of text
var levelMarks = map[manifests.Level]string{manifests.Noted: "·", manifests.Warned: "⚠", manifests.Refused: "✗"}

// Validates the folder or the pack the words name, answered as a report of text: what an install would do of it, then each finding at its
// file and line, the refusals first
func (v *Verbs) validate(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	path := strings.TrimSpace(strings.Join(given.Words, " "))
	if path == "" {
		return "", given.Wrong("Name the whole path of an extension's folder or of a pack's file.")
	}
	r, err := v.service.host.Validate(ctx, cfg, path)
	if err != nil {
		return "", err
	}
	return validated(r), nil
}

// A validation as a report of text
func validated(r *extensions.Report) string {
	var out strings.Builder
	what := "The extension " + strs.Filled(r.Title, r.Name, r.Path)
	if r.Pack {
		what = "The pack " + strs.Filled(r.Name, r.Path)
	}
	switch {
	case r.Refused():
		fmt.Fprintf(&out, "✗ **%s**: an install refuses it.\n", what)
	case slices.ContainsFunc(r.Findings, func(f manifests.Finding) bool { return f.Level == manifests.Warned }):
		fmt.Fprintf(&out, "⚠ **%s**: an install takes it, with what follows to look at.\n", what)
	default:
		fmt.Fprintf(&out, "✓ **%s**: an install takes it as it is.\n", what)
	}
	findings := slices.Clone(r.Findings)
	slices.SortStableFunc(findings, func(a, b manifests.Finding) int { return int(b.Level) - int(a.Level) })
	for _, f := range findings {
		where := f.File
		if f.Line > 0 {
			where += fmt.Sprintf(":%d", f.Line)
		}
		fmt.Fprintf(&out, "%s %s: %s\n", levelMarks[f.Level], where, f.Text)
	}
	if len(r.Allows) > 0 {
		out.WriteString("\n**It may**\n")
		for _, line := range r.Allows {
			out.WriteString("- " + line + "\n")
		}
	}
	if len(r.Registered) > 0 {
		out.WriteString("\n**Its code registered**\n")
		for _, noun := range slices.Sorted(maps.Keys(r.Registered)) {
			out.WriteString("- " + strs.Capital(strs.Plural(noun)) + ": " + strings.Join(r.Registered[noun], ", ") + "\n")
		}
	}
	return strings.TrimSpace(out.String())
}
