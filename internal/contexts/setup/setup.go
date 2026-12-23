package setup

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
)

type blank struct{}

// Register adds blank-slate setup defaults that disable automatic session summarization.
func Register(host *setup.Setup) {
	host.Register(blank{})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

func (blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{{Key: contextsconfig.Enabled, To: false, Title: "Long sessions shortened", Said: "off"}}
}
