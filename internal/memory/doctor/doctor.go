package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	memory *memory.Memory
}

// Register registers health checks for the external memory service and checkpoint requirements.
func Register(host *doctor.Doctor, mh *memory.Memory) {
	host.Register(checks{memory: mh})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "memory.service", Title: "Memory service", Area: doctor.AreaExtensions, Order: 50, Run: c.service},
		{Name: "memory.checkpoint", Title: "Checkpoints before summaries", Area: doctor.AreaExtensions, Order: 51, Run: c.checkpoint},
	}
}

// checkpoint verifies that a checkpoint-capable memory service is active when Require a checkpoint is enabled.
func (c checks) checkpoint(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(contextsconfig.CheckpointRequired) {
		return nil, nil
	}
	if c.memory.Checkpoints(cfg) {
		kind, _ := c.memory.Uses(cfg)
		return []doctor.Finding{{Status: doctor.Good, Text: kind.Title + " saves a checkpoint before each summary"}}, nil
	}
	who := "Local notes do"
	if kind, ok := c.memory.Uses(cfg); ok {
		who = kind.Title + " does"
	}
	return []doctor.Finding{{Status: doctor.Fail, Key: "none",
		Text: who + " not save session checkpoints while Require a checkpoint is enabled, so summarization is blocked and long sessions stop",
		Fix:  "Select a checkpoint-capable memory service in /memory, or disable Require a checkpoint.",
		Repair: func(context.Context) (string, error) {
			return "Require a checkpoint disabled; sessions can be summarized again", cfg.Set(contextsconfig.CheckpointRequired, false)
		}}}, nil
}

// service verifies that any configured external memory service is available, configured, open, and responsive.
func (c checks) service(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	own := c.memory.Own(cfg)
	name := strings.TrimSpace(own.GetString(memoryconfig.Service))
	if name == "" {
		return nil, nil
	}
	kind, known := c.memory.KindOf(own, name)
	if !known {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Memory service " + name + " is unavailable; using local notes only",
			Key: "unknown", Fix: "Choose a memory service in /memory, or install the extension that provides it.",
			Repair: func(context.Context) (string, error) {
				return "Switched to local notes only", own.Set(memoryconfig.Service, "")
			}}}, nil
	}
	if kind.Lacks != nil {
		if lacks := kind.Lacks(own); lacks != "" {
			return []doctor.Finding{{Status: doctor.Fail, Text: kind.Title + " is missing required configuration", Detail: strings.TrimSuffix(lacks, "."),
				Fix: lacks + " Set it up in /memory.", Key: "lacks"}}, nil
		}
	}
	if _, ok := c.memory.Service(cfg); !ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: kind.Title + " failed to start", Key: "closed",
			Fix: "Check its settings in /memory. The log has the reason."}}, nil
	}
	// Warn when repeated timeouts have opened the circuit breaker for this service.
	if stuck, skipped := c.memory.Stuck(cfg); stuck > 0 || skipped > 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: kind.Title + " is timing out repeatedly; messages are skipping memory recall",
			Detail: strs.Count(stuck, "call") + " overdue, " + strs.Count(skipped, "call") + " skipped", Key: "late",
			Fix: "Check service health. If responses are slow, increase Recall time limit under Memory in /settings."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: kind.Title + " is active"}}, nil
}
