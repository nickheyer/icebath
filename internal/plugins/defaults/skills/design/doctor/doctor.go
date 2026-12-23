package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	packs *packs.Packs
}

func Register(registry *doctor.Registry, p *packs.Packs) {
	registry.Register(checks{packs: p})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "design.payload", Title: "Design skill packs", Area: doctor.AreaExtensions, Order: 30, Run: c.payload},
		{Name: "design.node", Title: "Node for Hallmark", Area: doctor.AreaExtensions, Order: 31, Run: c.node},
		{Name: "design.engine", Title: "Impeccable engine", Area: doctor.AreaExtensions, Order: 32, Limit: time.Minute, Run: c.engine},
	}
}

// payload checks whether enabled design packs are materialized and reports overriding environment variables.
func (c checks) payload(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var on []string
	for _, pack := range packs.List() {
		if cfg.GetBool(pack.Key) {
			on = append(on, pack.Title)
		}
	}
	if len(on) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	tree, err := c.packs.Tree(cfg)
	if err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Design skill packs cannot be materialized", Detail: err.Error(),
			Fix: "Free disk space or ensure " + payload.Folder(cfg) + " is writable.", Key: "tree"})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.And(on) + " served from " + tree.Root})
	}
	if over := packs.Overrides(cfg); len(over) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Environment variables override design skill settings",
			Detail: strs.And(over), Fix: "Unset them in the profile's .env file to use the configured settings.", Key: "overrides"})
	}
	return out, nil
}

// node checks whether Node is installed when Hallmark is enabled.
func (c checks) node(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !packs.On(cfg, packs.Hallmark) {
		return nil, nil
	}
	if program, ok := c.packs.Node(); ok {
		return []doctor.Finding{{Status: doctor.Good, Text: "Hallmark scripts use " + program}}, nil
	}
	status := doctor.Note
	if cfg.GetBool(designconfig.HallmarkLint) || len(cfg.GetStringSlice(designconfig.HallmarkLintProjects)) > 0 {
		status = doctor.Warn
	}
	return []doctor.Finding{{Status: status, Text: "Node is missing, and Hallmark scripts and lint require it",
		Fix: "Run /hallmark-install, which installs Node, or install Node with your icebath client.", Key: "missing",
		Repair: func(ctx context.Context) (string, error) {
			if _, err := c.packs.Hallmark(ctx, cfg, true, "theme"); err != nil {
				return "", err
			}
			return "Node is installed for Hallmark scripts.", nil
		}}}, nil
}

// engine checks whether the Impeccable engine is available when Impeccable is enabled.
func (c checks) engine(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !packs.On(cfg, packs.Impeccable) {
		return nil, nil
	}
	resolver, found, passed, err := c.packs.Engine(ctx, cfg, false)
	if resolver == nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Failed to resolve Impeccable engine", Detail: err.Error(), Key: "tree"}}, nil
	}
	var out []doctor.Finding
	for _, why := range passed {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Skipped an Impeccable engine candidate", Detail: why, Key: "passed"})
	}
	if err == nil {
		return append(out, doctor.Finding{Status: doctor.Good, Text: "Impeccable engine: " + found.Program}), nil
	}
	status := doctor.Note
	if !packs.HooksOff(cfg) {
		status = doctor.Warn
	}
	return append(out, doctor.Finding{Status: status, Text: "Impeccable engine " + resolver.Pinned() + " is not installed, so edit checks " +
		"are skipped until it is", Detail: err.Error(), Fix: "Run /design engine install, or set " + designconfig.ImpeccableEngine +
		" to an Impeccable executable.", Key: "missing",
		Repair: func(ctx context.Context) (string, error) {
			_, found, _, err := c.packs.Engine(ctx, cfg, true)
			if err != nil {
				return "", err
			}
			return "Impeccable engine: " + found.Program + ".", nil
		}}), nil
}
