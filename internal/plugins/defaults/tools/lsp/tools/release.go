package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
)

// releaseHold returns the installer arguments that hold back Node package versions younger than the profile's minimum release age, or
// nil when the hold is off or the installer has no such option. npm takes a --before date, and when a release age exception lists one
// of specs at a version younger than the hold, it also returns the NodeHold the install is checked with afterwards; pnpm takes the age
// in minutes and the exempt specs as exclusions, which cover only those exact versions.
func (m *Servers) releaseHold(ctx context.Context, cfg *config.Config, runner *packages.Runner, pm, tool, dir string,
	specs []string) ([]string, *packages.NodeHold) {
	switch pm {
	case "npm":
		return m.packages.HoldNode(ctx, cfg, runner, tool, dir, specs)
	case "pnpm":
		days := max(cfg.GetInt(packagesconfig.ReleaseAge), 0)
		out := []string{fmt.Sprintf("--config.minimum-release-age=%d", days*24*60)}
		if days == 0 {
			return out, nil
		}
		for _, spec := range specs {
			if at := strings.LastIndex(spec, "@"); at > 0 && packages.Exempt(cfg, spec[:at], spec[at+1:]) {
				out = append(out, "--config.minimum-release-age-exclude="+spec)
			}
		}
		return out, nil
	}
	return nil, nil
}
