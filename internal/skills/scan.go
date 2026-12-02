package skills

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Scans a folder from the source with the guard of the hub, such as a plugin being installed: false when no registrant scans
func (r *Registry) Scan(ctx context.Context, cfg *config.Config, dir, source string) (Verdict, bool, error) {
	scanner, ok := capability[Scanner](r)
	if !ok {
		return Verdict{}, false, nil
	}
	verdict, err := scanner.Scan(ctx, cfg, dir, source)
	return verdict, true, err
}
