package setup

import (
	"github.com/nickheyer/icebath/internal/config"
	contextsconfig "github.com/nickheyer/icebath/internal/contexts/config"
	"github.com/nickheyer/icebath/internal/setup"
)

type blank struct{}

// Registers what the blank slate does of long chats: none is shortened by a summary of what came before
func Register(host *setup.Setup) {
	host.Register(blank{})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

func (blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{{Key: contextsconfig.Enabled, To: false, Title: "Long chats shortened", Said: "off"}}
}
