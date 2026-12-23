package status

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	tools *tools.Tools
}

func Register(host *status.Status, tl *tools.Tools) {
	host.Register(report{tools: tl})
}

// Sections builds the full tools status section, including counts, redaction, edit approval, toolsets, and places.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	defs := r.tools.Of(cfg)
	titles := tools.Groups(defs)
	row := status.Row{Label: "Tools", Value: strs.Count(len(defs), "tool")}
	off := 0
	// Group tools by their group heading and count disabled tools per group.
	var groups []string
	count, turned := map[string]int{}, map[string]int{}
	for _, def := range defs {
		group := strs.Filled(titles[def.Toolset], "Other")
		if count[group] == 0 {
			groups = append(groups, group)
		}
		count[group]++
		if slices.Contains(disabled, def.Name) {
			turned[group]++
			off++
		}
	}
	if off > 0 {
		row.Value += ", " + strs.Number(float64(off)) + " off"
	}
	for _, group := range groups {
		item := status.Row{Label: group, Value: strs.Count(count[group], "tool")}
		if turned[group] > 0 {
			item.Value += ", " + strs.Number(float64(turned[group])) + " off"
		}
		row.Rows = append(row.Rows, item)
	}
	redaction := status.Row{Label: "Secrets in tool output", Value: "Masked", Mark: status.Good}
	if !cfg.GetBool(toolsconfig.RedactSecrets) {
		redaction.Value, redaction.Mark = "Sent to the model unmasked", status.Warn
	}
	edits := status.Row{Label: "Edit approval", Value: cfg.GetString(toolsconfig.EditApproval)}
	for _, option := range toolsconfig.Edits() {
		if option.Value == edits.Value {
			edits.Value = option.Title + ": " + strs.Lower(option.About)
		}
	}
	rows := []status.Row{row, redaction, phones(cfg), edits, r.searching(cfg), r.toolsets(cfg), r.places(cfg)}
	if held, ok := r.held(cfg); ok {
		rows = append(rows, held)
	}
	if unfit := r.tools.Unfit(cfg); len(unfit) > 0 {
		row := status.Row{Label: "Tool schemas", Value: strs.Count(len(unfit), "tool") + " sent without argument constraints", Mark: status.Warn,
			Notes: []string{"These schemas could not be repaired. The model receives an unconstrained object schema for each tool."}}
		for _, tool := range unfit {
			row.Rows = append(row.Rows, status.Row{Label: tool.Def.Label(), Value: tool.Why})
		}
		rows = append(rows, row)
	}
	return []status.Section{{Name: status.Tools, Rows: rows}}
}

// phones returns the status row for phone-number redaction in replies and chat messages.
func phones(cfg *config.Config) status.Row {
	if cfg.GetBool(toolsconfig.RedactPhones) {
		return status.Row{Label: "Phone numbers in replies", Value: "Masked", Mark: status.Good}
	}
	return status.Row{Label: "Phone numbers in replies", Value: "Shown in replies and chat messages", Mark: status.Warn,
		Notes: []string{"Other secrets remain masked, and logs and tool output still mask phone numbers."}}
}

// toolsets returns the status row summarizing toolsets, composites, custom sets, and any problems.
func (r report) toolsets(cfg *config.Config) status.Row {
	sets := r.tools.Sets(cfg)
	listed := sets.List()
	row := status.Row{Label: "Toolsets", Value: strs.Count(len(listed), "toolset")}
	composites, own := 0, 0
	for _, set := range listed {
		if len(set.Members) == 0 {
			continue
		}
		composites++
		if set.Own {
			own++
		}
		item := status.Row{Label: set.Name, Value: "Includes " + strings.Join(set.Members, ", ") + ", " + strs.Count(len(set.Tools), "tool")}
		if set.Own {
			item.Value += ", custom"
		}
		row.Rows = append(row.Rows, item)
	}
	row.Value += ", " + strs.Count(composites, "composite")
	if own > 0 {
		row.Value += ", " + strs.Number(float64(own)) + " custom"
	}
	if problems := sets.Problems(); len(problems) > 0 {
		row.Mark, row.Notes = status.Warn, problems
	}
	return row
}

// places returns the status row summarizing configured places and overrides.
func (r report) places(cfg *config.Config) status.Row {
	sets := r.tools.Sets(cfg)
	places := r.tools.Places()
	row := status.Row{Label: "Places", Value: strs.Count(len(places), "place")}
	changed := 0
	for _, bundle := range places {
		held := sets.Select(cfg, bundle.Surface, bundle)
		item := status.Row{Label: bundle.Title, Value: strs.Count(len(held.Tools), "tool") + " from " + held.Base}
		var changes []string
		if held.Base != bundle.Toolset {
			changes = append(changes, "uses "+held.Base+" instead of "+bundle.Toolset)
		}
		if len(held.On) > 0 {
			changes = append(changes, "enabled "+strings.Join(held.On, ", "))
		}
		if len(held.Off) > 0 {
			changes = append(changes, "disabled "+strings.Join(held.Off, ", "))
		}
		if len(changes) > 0 {
			changed++
			item.Value += ", " + strings.Join(changes, ", ")
		}
		if len(held.Problems) > 0 {
			item.Mark, item.Notes = status.Warn, held.Problems
		}
		if len(held.Tools) == 0 {
			item.Mark = status.Warn
			item.Notes = append(item.Notes, "No tools are enabled for this place.")
		}
		row.Rows = append(row.Rows, item)
	}
	if changed > 0 {
		row.Value += ", " + strs.Number(float64(changed)) + " changed"
	}
	return row
}

// held returns a status row when code-execution tools are withheld because command tools are unavailable.
func (r report) held(cfg *config.Config) (status.Row, bool) {
	held, why := r.tools.Withheld(cfg)
	if len(held) == 0 {
		return status.Row{}, false
	}
	titles := make([]string, len(held))
	for i, def := range held {
		titles[i] = def.Label()
	}
	verb, remain := " runs", "remains"
	if len(held) > 1 {
		verb, remain = " run", "remain"
	}
	row := status.Row{Label: "Code execution tools", Value: "Unavailable: " + why.Said(), Mark: status.Off,
		Notes: []string{strs.And(titles) + verb + " agent-written code, which is equivalent to running commands, and " + remain +
			" unavailable until a command tool is enabled."}}
	if why.Lacks != "" {
		row.Notes = append(row.Notes, strs.Full(why.Lacks))
	}
	return row, true
}

// searching returns the status row for tool search configuration and token overhead.
func (r report) searching(cfg *config.Config) status.Row {
	assembly := r.tools.Catalog(cfg)
	s := assembly.Searching
	row := status.Row{Label: "Tool search", Notes: []string{assembly.About()}}
	switch {
	case assembly.Found == 0:
		row.Value, row.Mark, row.Notes = "Not needed", status.Off, nil
	case assembly.On:
		row.Value, row.Mark = "On, searches "+strs.Count(assembly.Found, "tool"), status.Good
	case s.Enabled == toolsconfig.SearchOff && assembly.Tokens >= assembly.Threshold:
		row.Value, row.Mark = "Off", status.Warn
		row.Notes = []string{fmt.Sprintf("The %s indexed would use about %s (above the %s threshold) and are sent with every message.",
			strs.Count(assembly.Found, "tool"), strs.Count(assembly.Tokens, "token"), strs.Count(assembly.Threshold, "token"))}
	case s.Enabled == toolsconfig.SearchOff:
		row.Value, row.Mark = "Off", status.Off
	default:
		row.Value = "Automatic (inactive)"
	}
	row.Rows = []status.Row{{Label: "Listing", Value: strs.Capital(s.Listing)}, {Label: "Search results",
		Value: strs.Number(float64(s.Default)) + ", max " + strs.Number(float64(s.Most))}}
	return row
}
