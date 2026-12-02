package hooks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks"
)

func Register(registries *plugins.Registries) {
	shellhooks.Register(registries)
	langfuse.Register(registries)
	diskcleanup.Register(registries)
	securityguidance.Register(registries)
	nemorelay.Register(registries)
}
