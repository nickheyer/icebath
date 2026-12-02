package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	memory *memory.Memory
}

// Registers the check of the outside service that remembers for the agent
func Register(host *doctor.Doctor, mh *memory.Memory) {
	host.Register(checks{memory: mh})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "memory.service", Title: "Memory service", Area: doctor.AreaExtensions, Order: 50, Run: c.service},
		{Name: "memory.checkpoint", Title: "Checkpoints before summaries", Area: doctor.AreaExtensions, Order: 51, Run: c.checkpoint},
	}
}

// Whether a session can be summarized while Require a checkpoint is on: only a memory service that keeps a durable checkpoint of what a
// summary folds away lets one go ahead, alpha's fail closed rule, so with any other every long session stops at its window
func (c checks) checkpoint(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(contextsconfig.CheckpointRequired) {
		return nil, nil
	}
	if c.memory.Checkpoints(cfg) {
		kind, _ := c.memory.Uses(cfg)
		return []doctor.Finding{{Status: doctor.Good, Text: kind.Title + " saves a checkpoint before each summary"}}, nil
	}
	who := "The agent's notes save"
	if kind, ok := c.memory.Uses(cfg); ok {
		who = kind.Title + " saves"
	}
	return []doctor.Finding{{Status: doctor.Fail, Key: "none",
		Text: who + " no checkpoint of a session while Require a checkpoint is on, so no session is summarized and long ones stop",
		Fix:  "Pick a memory service that saves checkpoints in /memory, or turn Require a checkpoint off.",
		Repair: func(context.Context) (string, error) {
			return "Require a checkpoint is off, so sessions are summarized again", cfg.Set(contextsconfig.CheckpointRequired, false)
		}}}, nil
}

// Whether the memory service the profile names is one icebath has, has what it needs and opens; nothing to say of a profile that uses the
// notes alone
func (c checks) service(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	own := c.memory.Own(cfg)
	name := strings.TrimSpace(own.GetString(memoryconfig.Service))
	if name == "" {
		return nil, nil
	}
	kind, known := c.memory.KindOf(own, name)
	if !known {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The memory service " + name + " is none icebath has, so the agent remembers with " +
			"its notes alone", Key: "unknown", Fix: "Choose a memory service in /memory, or install the extension that brings it.",
			Repair: func(context.Context) (string, error) {
				return "The agent remembers with its notes alone", own.Set(memoryconfig.Service, "")
			}}}, nil
	}
	if kind.Lacks != nil {
		if lacks := kind.Lacks(own); lacks != "" {
			return []doctor.Finding{{Status: doctor.Fail, Text: kind.Title + " can't remember for the agent", Detail: strings.TrimSuffix(lacks, "."),
				Fix: lacks + " Set it up in /memory.", Key: "lacks"}}, nil
		}
	}
	if _, ok := c.memory.Service(cfg); !ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: kind.Title + " does not open", Key: "closed",
			Fix: "Check its settings in /memory; the log says why it did not open."}}, nil
	}
	// A service whose calls keep running past their bound is asked no more until it answers again, so messages go without its recall
	if stuck, skipped := c.memory.Stuck(cfg); stuck > 0 || skipped > 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: kind.Title + " keeps running late, so messages go without what it recalls",
			Detail: strs.Count(stuck, "call") + " running late, " + strs.Count(skipped, "call") + " skipped", Key: "late",
			Fix: "Check that the service answers. If it is slow, raise Recall time limit under Memory in /settings."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: kind.Title + " remembers for the agent"}}, nil
}
