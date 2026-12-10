//go:build !linux && !darwin && !windows

package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// platformTitle is the section heading for generic operating system checks.
const platformTitle = "Operating system"

// Shared returns "" on unsupported platforms.
func Shared(string) string {
	return ""
}

// layered returns false on unsupported platforms.
func layered(string) bool {
	return false
}

// platform returns no extra checks on unsupported platforms.
func platform(context.Context, *config.Config) ([]Finding, error) {
	return nil, nil
}
