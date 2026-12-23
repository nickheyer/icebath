package automation

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/delivery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks"
)

func Register(registries *plugins.Registries) {
	delivery.Register(registries)
	cron.Register(registries)
	webhooks.Register(registries)
	teamspipeline.Register(registries)
	loops.Register(registries)
	kanban.Register(registries)
	batch.Register(registries)
}
