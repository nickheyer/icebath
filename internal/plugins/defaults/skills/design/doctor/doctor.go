package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	designconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
		{Name: "design.engine", Title: "Engine of Impeccable", Area: doctor.AreaExtensions, Order: 32, Limit: time.Minute, Run: c.engine},
	}
}

// Whether the files of the packs that are on are written where their skills are served from, and the variables that override the settings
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
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The design skill packs can't be served", Detail: err.Error(),
			Fix: "Free space on the disk, or make " + payload.Folder(cfg) + " one icebath can write.", Key: "tree"})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.And(on) + " served from " + tree.Root})
	}
	if over := packs.Overrides(cfg); len(over) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Variables of the environment override the settings of the design skills",
			Detail: strs.And(over), Fix: "Unset them in the profile's .env when the settings are to decide.", Key: "overrides"})
	}
	return out, nil
}

// Whether Node is installed for Hallmark's scripts and its lint, while Hallmark is on
func (c checks) node(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !packs.On(cfg, packs.Hallmark) {
		return nil, nil
	}
	if program, ok := c.packs.Node(); ok {
		return []doctor.Finding{{Status: doctor.Good, Text: "Hallmark's scripts run on " + program}}, nil
	}
	status := doctor.Note
	if cfg.GetBool(designconfig.HallmarkLint) || len(cfg.GetStringSlice(designconfig.HallmarkLintProjects)) > 0 {
		status = doctor.Warn
	}
	return []doctor.Finding{{Status: status, Text: "Node, which Hallmark's scripts and its lint run on, is not installed",
		Fix: "Install node in /programs, or run /hallmark-install.", Key: "missing",
		Repair: func(ctx context.Context) (string, error) {
			if _, err := c.packs.Hallmark(ctx, cfg, true, "theme"); err != nil {
				return "", err
			}
			return "Node is installed for Hallmark's scripts.", nil
		}}}, nil
}

// Whether Impeccable's engine is on this computer while Impeccable is on, since its checks of what the agent writes wait for it
func (c checks) engine(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !packs.On(cfg, packs.Impeccable) {
		return nil, nil
	}
	resolver, found, passed, err := c.packs.Engine(ctx, cfg, false)
	if resolver == nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Impeccable's engine can't be looked for", Detail: err.Error(), Key: "tree"}}, nil
	}
	var out []doctor.Finding
	for _, why := range passed {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "An engine of Impeccable was passed over", Detail: why, Key: "passed"})
	}
	if err == nil {
		return append(out, doctor.Finding{Status: doctor.Good, Text: "Impeccable's engine is " + found.Program}), nil
	}
	status := doctor.Note
	if !packs.HooksOff(cfg) {
		status = doctor.Warn
	}
	return append(out, doctor.Finding{Status: status, Text: "Impeccable's engine " + resolver.Pinned() + " is not on this computer, so its " +
		"checks of what the agent writes wait for it", Detail: err.Error(), Fix: "Run /design engine install, or name an engine under " +
		"Engine program in the Design skills settings.", Key: "missing",
		Repair: func(ctx context.Context) (string, error) {
			_, found, _, err := c.packs.Engine(ctx, cfg, true)
			if err != nil {
				return "", err
			}
			return "Impeccable's engine is " + found.Program + ".", nil
		}}), nil
}
