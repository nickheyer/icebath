package server

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// NeedsModel reports whether a new run under settings needs a model of its own: not while a mixture answers every reply, which is
// when modelless never refuses a top-level session (runner.Modeler). The kanban pre-start check asks it before a worker starts.
func (d Driver) NeedsModel(settings *config.Config) bool {
	return strings.TrimSpace(settings.GetString(agentconfig.MixtureActive)) == ""
}
