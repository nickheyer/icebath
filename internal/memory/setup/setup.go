package setup

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
)

type blank struct{}

// Register registers blank-slate defaults that disable built-in memory and user profile notes.
func Register(host *setup.Setup) {
	host.Register(blank{})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

func (blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{
		{Key: memoryconfig.MemoryEnabled, To: false, Title: "Memory", Said: "off"},
		{Key: memoryconfig.UserEnabled, To: false, Title: "Notes about you", Said: "off"},
	}
}
