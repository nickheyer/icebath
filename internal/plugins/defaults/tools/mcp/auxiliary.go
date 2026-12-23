package mcp

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: mcpconfig.Task, Title: "MCP sampling", About: "The model for text requested by MCP servers", Order: 80,
		Timeout: 30}}
}
