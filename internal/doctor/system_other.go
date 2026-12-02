//go:build !linux && !darwin && !windows

package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Heading of the checks of what this operating system asks of icebath
const platformTitle = "Operating system"

// Kinds of file system are not told apart here
func Shared(string) string {
	return ""
}

// No container is told apart here
func layered(string) bool {
	return false
}

// This operating system asks nothing of its own of icebath
func platform(context.Context, *config.Config) ([]Finding, error) {
	return nil, nil
}
