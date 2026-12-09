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
// the guard learns new attacks after a skill was installed, and a skill's scripts run as the user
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
	var unscanned []string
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
		// Scanned as the skill it is, from where it came, judged by the trust its record gives it: a record without one is judged as
		// community, never by what the publisher's identifier would earn
		verdict, err := c.skills.ScanSkill(ctx, cfg, folder, cmp.Or(entry.Identifier, entry.Source), cmp.Or(entry.Trust, "community"))
		if err != nil {
			unscanned = append(unscanned, name)
			continue
		}
		scanned++
		if verdict.Level != "dangerous" && verdict.Allowed {
			continue
		}
		// A caution the skill's trust does not let through, such as a read of a key its commands never receive, weighs less than danger
		severity, title := security.High, "The guard calls the skill "+name+" dangerous"
		if verdict.Level != "dangerous" {
			severity, title = security.Medium, "The guard advises caution with the skill "+name
		}
		out = append(out, security.Finding{Key: name, Severity: severity, Title: title,
			About: strs.Full(cmp.Or(verdict.Reason, "Its scan found content that blocks installs.")) + " " + strings.TrimSpace(verdict.Report) +
				" The skill came from " + cmp.Or(entry.Identifier, entry.Source) + ", and the agent follows it and runs its scripts as you.",
			Fix: "Remove the skill in /skills unless you read it and trust it."})
	}
	if scanned > 0 {
		security.Looked(ctx, "Scanned "+strs.Count(scanned, "skill")+" from the hub")
	}
	if len(unscanned) > 0 {
		security.Looked(ctx, "Could not scan "+strs.And(unscanned)+", so the guard says nothing of them")
	}
	return out, nil
}
