//go:build !darwin

package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
)

// look reports the step as not applicable because only macOS asks for folder permissions one folder at a time.
func (diskAccess) look(context.Context, *config.Config, Caller) firstrun.Found {
	return firstrun.Found{Absent: true}
}
