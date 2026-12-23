//go:build !linux && !darwin && !windows

package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// platformTitle returns the section heading for generic operating system checks.
func platformTitle() string { return "Operating system" }

// volumeID returns "" on unsupported platforms so disk falls back to capacity matching.
func volumeID(string) string {
	return ""
}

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
