package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ToolsOf lists the tools the server name offers, each with whether its tool filter lets the agent use it: from the running connection
// when the server is connected, from a new one otherwise.
func (m *Servers) ToolsOf(ctx context.Context, cfg *config.Config, name string) ([]Summary, error) {
	settings := m.Settings(cfg, name)
	if settings == nil {
		return nil, fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
	}
	if live, ok := m.Live(cfg, name); ok {
		return live.Tools, nil
	}
	probe, err := m.Probe(ctx, cfg, name, settings, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("The tools of %s could not be read, because connecting to it failed: %s %s", name, strs.Full(err.Error()),
			NextStep(name, err))
	}
	return probe.Tools, nil
}

// SetTools turns tools of the server name on (true) or off (false) for the agent, and returns every tool the server offers with whether
// it is on afterwards. It rewrites the server's tool filter with the server's own matcher: every tool on clears the filter, otherwise the
// server keeps its include mode (or takes it when it has no exclude list) or its exclude mode, the glob patterns of the list that catch
// no tool of the other side stay, and plain names are added for the tools no kept pattern catches. A server an extension brings keeps
// the filter with the person's other changes to it.
func (m *Servers) SetTools(ctx context.Context, cfg *config.Config, name string, tools map[string]bool) ([]Summary, error) {
	listed, err := m.ToolsOf(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	for tool := range tools {
		if !slices.ContainsFunc(listed, func(offered Summary) bool { return offered.Name == tool }) {
			return nil, fmt.Errorf("%s offers no tool named %s. Send /mcp tools %s for the tools it offers.", name, tool, name)
		}
	}
	var picked, dropped []string
	for i, tool := range listed {
		if want, ok := tools[tool.Name]; ok {
			listed[i].On = want
		}
		if listed[i].On {
			picked = append(picked, tool.Name)
		} else {
			dropped = append(dropped, tool.Name)
		}
	}
	p := m.pool(cfg)
	s := parseSpec(p.cfg, name, m.Settings(cfg, name), p.workspaceDir())
	switch {
	case len(dropped) == 0:
		err = m.SetFilter(cfg, name, "", nil)
	case s.Included || len(s.Exclude) == 0:
		err = m.SetFilter(cfg, name, "include", keepGlobs(s.Include, picked, dropped))
	default:
		err = m.SetFilter(cfg, name, "exclude", keepGlobs(s.Exclude, dropped, picked))
	}
	if err != nil {
		return nil, err
	}
	return listed, nil
}

// keepGlobs rewrites the list of a tool filter so it names the tools of named and none of others: a glob pattern of filter stays when it
// catches no tool of others, and a plain name is added for every tool of named no kept pattern catches.
func keepGlobs(filter, named, others []string) []string {
	out := []string{}
	for _, pattern := range filter {
		if strings.ContainsAny(pattern, "*?[") && !slices.ContainsFunc(others, func(tool string) bool { return matches(tool, []string{pattern}) }) {
			out = append(out, pattern)
		}
	}
	for _, tool := range named {
		if !matches(tool, out) {
			out = append(out, tool)
		}
	}
	return out
}
