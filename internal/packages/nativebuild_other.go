//go:build !windows

package packages

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// nativeEnvironment returns base unchanged: off Windows a source build uses the system toolchain, which preflight checks.
func (h *Packages) nativeEnvironment(_ context.Context, _ *config.Config, _ *Extra, _ string, base map[string]string, _ Reporter) (map[string]string, error) {
	return base, nil
}
