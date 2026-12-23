package secrets

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword"
)

// Register adds built-in secret stores and password managers in default priority order.
func Register(registries *plugins.Registries) {
	onepassword.Register(registries)
	bitwarden.Register(registries)
	command.Register(registries)
}
