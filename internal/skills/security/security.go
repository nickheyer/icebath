package security

import (
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	skills *skills.Registry
}

// Whether a skill the hub installed holds what its guard calls dangerous, scanned again as alpha's skills audit with its deep scan does:
// the guard learns new attacks after a skill was installed, and a skill's scripts run as the person
func Register(host *security.Security, registry *skills.Registry) {
	host.Register(checks{skills: registry})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "skills.scan", Title: "Skills from the hub", Run: c.hub}}
}

func (c checks) hub(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "skills")
	lock, err := skills.ReadLock(dir)
	if err != nil {
		return nil, err
	}
	root := fsx.Resolved(dir)
	var out []security.Finding
	scanned := 0
	for _, name := range slices.Sorted(maps.Keys(lock.Installed)) {
		entry := lock.Installed[name]
		if entry == nil || strings.TrimSpace(entry.InstallPath) == "" || entry.Trust == "builtin" {
			continue
		}
		folder := filepath.Join(dir, filepath.FromSlash(entry.InstallPath))
		if !fsx.Within(fsx.Resolved(folder), root) || !fsx.IsDir(folder) {
			continue
		}
		verdict, ran, err := c.skills.Scan(ctx, cfg, folder, cmp.Or(entry.Trust, "community"))
		if err != nil || !ran {
			continue
		}
		scanned++
		if verdict.Level != "dangerous" && verdict.Allowed {
			continue
		}
		out = append(out, security.Finding{Key: name, Severity: security.High, Title: "The guard calls the skill " + name + " dangerous",
			About: strs.Full(cmp.Or(verdict.Reason, "Its scan found what installs are refused for.")) + " " + strings.TrimSpace(verdict.Report) +
				" The skill came from " + cmp.Or(entry.Identifier, entry.Source) + ", and the agent follows it and runs its scripts as you.",
			Fix: "Remove the skill in /skills unless you read it and trust it."})
	}
	if scanned > 0 {
		security.Looked(ctx, "Scanned "+strs.Count(scanned, "skill")+" from the hub")
	}
	return out, nil
}
