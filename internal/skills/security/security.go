package security

import (
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	skills *skills.Registry
}

// Register registers a hub skill security check that re-scans installed skills with the deep scanner.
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
		// Scan using the skill's recorded source and trust level (defaulting to community if missing).
		verdict, err := c.skills.ScanSkill(ctx, cfg, folder, cmp.Or(entry.Identifier, entry.Source), cmp.Or(entry.Trust, "community"))
		if err != nil {
			unscanned = append(unscanned, name)
			continue
		}
		scanned++
		if verdict.Level != "dangerous" && verdict.Allowed {
			continue
		}
		// Caution-level findings (such as ungranted key reads) have lower severity than dangerous findings.
		severity, title := security.High, "Security guard flagged skill "+name+" as dangerous"
		if verdict.Level != "dangerous" {
			severity, title = security.Medium, "Security guard advised caution for skill "+name
		}
		out = append(out, security.Finding{Key: name, Severity: severity, Title: title,
			About: strs.Full(cmp.Or(verdict.Reason, "The scanner blocked this skill from installation.")) + " " + strings.TrimSpace(verdict.Report) +
				" Source: " + cmp.Or(entry.Identifier, entry.Source) + ". The agent follows this skill and executes its scripts as the current user.",
			Fix: "Remove the skill via /skills unless you have reviewed and trust it."})
	}
	if scanned > 0 {
		security.Looked(ctx, "Scanned "+strs.Count(scanned, "skill")+" from the hub")
	}
	if len(unscanned) > 0 {
		security.Looked(ctx, "Could not scan "+strs.And(unscanned)+"; no guard verdict available")
	}
	return out, nil
}
