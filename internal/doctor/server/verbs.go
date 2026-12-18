package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Verbs implements /doctor subcommands for chat sessions and apps.
type Verbs struct {
	doctor *doctor.Doctor
	// windows queries the calling window for its local terminal checks, or nil if unavailable.
	windows *windows
}

// Usage is the /doctor command syntax.
const Usage = "[fix|live|offline|all|list] [area|check...] | fix <finding> | dismiss <finding> | restore <finding> | help"

// guide is the /doctor help text.
const guide = "**/doctor** - diagnose and repair your icebath installation.\n" +
	"\n" +
	"  `/doctor`                    Run checks and show problems with suggested fixes\n" +
	"  `/doctor <area|check>...`      Run selected checks, such as models, cron or sessions.store\n" +
	"  `/doctor fix`                Apply available repairs, then check again\n" +
	"  `/doctor fix <finding>`      Repair a finding by its report ID, such as sessions.store/index\n" +
	"  `/doctor live`               Include live calls, such as a short reply from each fallback model\n" +
	"  `/doctor offline`            Skip network checks\n" +
	"  `/doctor all`                Include successful checks in the report\n" +
	"  `/doctor list`               List checks without running them\n" +
	"  `/doctor dismiss <finding>` Exclude an accepted finding from the count (restore undoes it)\n" +
	"\n" +
	"Areas: %s."

// marks maps finding statuses to display glyphs.
var marks = sync.OnceValue(func() map[doctor.Status]string {
	return map[doctor.Status]string{doctor.Good: "✓", doctor.Note: "·", doctor.Warn: "⚠", doctor.Fail: "✗"}
})

// Run executes a /doctor command string against cfg.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	given, err := slash.Parse("doctor", "", Usage, slash.Options{Flags: "fix repair live offline all"}, line, words)
	if err != nil {
		return "", err
	}
	first := ""
	if len(given.Words) > 0 {
		first = strings.ToLower(given.Words[0])
	}
	switch {
	case slash.Helping(first):
		var areas []string
		for _, area := range doctor.Areas() {
			areas = append(areas, string(area.ID))
		}
		return fmt.Sprintf(guide, strings.Join(areas, ", ")), nil
	case first == "dismiss" || first == "restore":
		if len(given.Words) != 2 {
			return "", slash.Wrong("doctor", Usage, "Specify one finding ID as shown in the report, such as sessions.store/index.")
		}
		ref := given.Words[1]
		if err := v.doctor.Dismiss(cfg, ref, first == "restore", v.windows.join(ctx, cfg, doctor.Ask{})); err != nil {
			return "", err
		}
		if first == "restore" {
			return "Restored " + ref + ".", nil
		}
		return "Dismissed " + ref + ". Undo with /doctor restore " + ref + ".", nil
	}
	ask := doctor.Ask{Repair: given.Has("fix") || given.Has("repair"), Live: given.Has("live"), Offline: given.Has("offline")}
	every, listing := given.Has("all"), false
	var refs []string
	for _, word := range given.Words {
		switch lower := strings.ToLower(word); {
		case lower == "fix" || lower == "repair":
			ask.Repair = true
		case lower == "live":
			ask.Live = true
		case lower == "offline":
			ask.Offline = true
		case lower == "all":
			every = true
		case lower == "list" || lower == "checks":
			listing = true
		case strings.Contains(word, "/"):
			refs = append(refs, word)
		default:
			ask.Only = append(ask.Only, word)
		}
	}
	// A finding paired with fix repairs only that finding. Without fix, its check runs.
	switch {
	case ask.Repair && len(refs) == 1 && len(ask.Only) == 0:
		ask.Finding = refs[0]
	case ask.Repair && len(refs) > 0:
		return "", slash.Wrong("doctor", Usage, "Specify at most one finding to repair, or run /doctor fix to repair all.")
	default:
		for _, ref := range refs {
			name, _, _ := strings.Cut(ref, "/")
			ask.Only = append(ask.Only, name)
		}
	}
	ask = v.windows.join(ctx, cfg, ask)
	if listing {
		plan, err := v.doctor.Plan(cfg, ask)
		if err != nil {
			return "", err
		}
		return listed(plan), nil
	}
	var results []doctor.Result
	summary, err := v.doctor.Run(ctx, cfg, ask, func(result doctor.Result) { results = append(results, result) })
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	return report(cfg.Profile(), ask, results, summary, every), nil
}

// listed formats the planned checks grouped by area for /doctor list.
func listed(plan []doctor.Check) string {
	if len(plan) == 0 {
		return "No matching doctor checks."
	}
	var out strings.Builder
	area := doctor.Area("")
	for _, check := range plan {
		if check.Area != area {
			area = check.Area
			fmt.Fprintf(&out, "\n**%s**\n", area.Title())
		}
		reach := ""
		switch check.Reach {
		case doctor.Online:
			reach = " (network)"
		case doctor.Live:
			reach = " (live)"
		}
		fmt.Fprintf(&out, "  %s - `%s`%s\n", check.Title, check.Name, reach)
	}
	return strings.TrimSpace(out.String())
}

// report formats check results, remediation steps, and summary counts as markdown.
func report(profile string, ask doctor.Ask, results []doctor.Result, summary doctor.Summary, every bool) string {
	slices.SortStableFunc(results, func(a, b doctor.Result) int { return order(a.Check, b.Check) })
	var out strings.Builder
	head := "Doctor"
	if profile != "" && profile != "default" {
		head += " (" + profile + ")"
	}
	fmt.Fprintf(&out, "**%s**: %s\n", head, counted(summary))
	area := doctor.Area("")
	fine := 0
	flush := func() {
		if fine > 0 {
			fmt.Fprintf(&out, "  ✓ %s passed\n", strs.Count(fine, "check"))
		}
		fine = 0
	}
	signs := marks()
	for _, result := range results {
		if result.Check.Area != area {
			flush()
			area = result.Check.Area
			fmt.Fprintf(&out, "\n**%s**\n", area.Title())
		}
		for _, repaired := range result.Repairs {
			if repaired.Err != nil {
				fmt.Fprintf(&out, "  ✗ %s: repair failed. %s\n", result.Check.Title, strs.Full(repaired.Err.Error()))
			} else {
				fmt.Fprintf(&out, "  ✓ %s: repaired. %s\n", result.Check.Title, repaired.Said)
			}
		}
		shown := false
		for _, finding := range result.Findings {
			dismissed := result.Dismissed(finding)
			if !every && (finding.Status == doctor.Good || dismissed) {
				continue
			}
			shown = true
			line := "  " + signs[finding.Status] + " " + result.Check.Title + ": " + finding.Text
			if finding.Detail != "" {
				line += " (" + finding.Detail + ")"
			}
			if dismissed {
				line += " - dismissed"
			}
			out.WriteString(line + "\n")
			if finding.Status != doctor.Good && !dismissed {
				if finding.Fix != "" {
					out.WriteString("      → " + finding.Fix + "\n")
				}
				if finding.Repair != nil {
					out.WriteString("      ↻ /doctor fix " + result.Check.Ref(finding) + "\n")
				}
			}
		}
		if !shown {
			fine++
		}
	}
	flush()
	if len(results) == 0 {
		out.WriteString("\nNo matching doctor checks.\n")
	}
	if len(summary.Fixes) > 0 {
		out.WriteString("\n**Recommended actions**\n")
		for i, fix := range summary.Fixes {
			fmt.Fprintf(&out, "  %d. %s\n", i+1, fix)
		}
	}
	switch {
	case summary.Repairable > 0 && !ask.Repair:
		fmt.Fprintf(&out, "\n%s can be repaired: /doctor fix\n", strs.Count(summary.Repairable, "finding"))
	case ask.Finding != "" && summary.Repaired+summary.Unrepaired == 0:
		out.WriteString("\n" + ask.Finding + " does not currently need repair.\n")
	case summary.Warnings+summary.Failures == 0 && summary.Checks > 0:
		out.WriteString("\nAll checks passed.\n")
	}
	if !ask.Live {
		out.WriteString("Live checks make real external calls (such as testing each model): /doctor live\n")
	}
	return strings.TrimSpace(out.String())
}

// order compares two checks by area display order, check order, and name.
func order(a, b doctor.Check) int {
	areas := doctor.Areas()
	at := func(id doctor.Area) int {
		return slices.IndexFunc(areas, func(area doctor.AreaInfo) bool { return area.ID == id })
	}
	if a.Area != b.Area {
		return at(a.Area) - at(b.Area)
	}
	if a.Order != b.Order {
		return a.Order - b.Order
	}
	return strings.Compare(a.Name, b.Name)
}

// counted formats the summary line for a doctor run.
func counted(summary doctor.Summary) string {
	parts := []string{strs.Count(summary.Checks, "check")}
	if summary.Failures > 0 {
		parts = append(parts, strs.Count(summary.Failures, "failure"))
	}
	if summary.Warnings > 0 {
		parts = append(parts, strs.Count(summary.Warnings, "warning"))
	}
	if summary.Repaired > 0 {
		parts = append(parts, strs.Count(summary.Repaired, "repair")+" succeeded")
	}
	if summary.Unrepaired > 0 {
		parts = append(parts, strs.Count(summary.Unrepaired, "repair")+" failed")
	}
	if summary.Dismissed > 0 {
		parts = append(parts, strs.Number(float64(summary.Dismissed))+" dismissed")
	}
	return strings.Join(parts, ", ") + " in " + strs.Span(summary.Took.Round(100*time.Millisecond))
}
