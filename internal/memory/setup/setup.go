package setup

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
)

type blank struct{}

// Registers what the blank slate does of memory: the agent's notes and what it keeps of the person, both off
func Register(host *setup.Setup) {
	host.Register(blank{})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

func (blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{
		{Key: memoryconfig.MemoryEnabled, To: false, Title: "Memory", Said: "off"},
		{Key: memoryconfig.UserEnabled, To: false, Title: "What the agent keeps of you", Said: "off"},
	}
}
