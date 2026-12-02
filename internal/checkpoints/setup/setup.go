package setup

import (
	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
)

type blank struct{}

// Registers what the blank slate does of file checkpoints: no snapshot of the files the agent changes is taken
func Register(host *setup.Setup) {
	host.Register(blank{})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

func (blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{{Key: checkpointsconfig.Enabled, To: false, Title: "File checkpoints", Said: "off"}}
}
