package doctor

import (
	"context"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	skills *skills.Registry
}

func Register(registry *doctor.Registry, registered *skills.Registry) {
	registry.Register(checks{skills: registered})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "curator.snapshots", Title: "Skill snapshots", Area: doctor.AreaExtensions, Order: 23, Run: c.snapshots},
		{Name: "curator.locks", Title: "Skill locks", Area: doctor.AreaExtensions, Order: 24, Run: c.locks},
	}
}

// locks reports which OS mechanism prevents commands from modifying locked skills locally, its limitations, and why stronger
// enforcement is inactive. It warns when skills are locked with no active enforcement.
func (c checks) locks(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	scope := c.skills.Scope(cfg, "")
	hold := scope.LockHold()
	detail := strings.Join(hold.Limits, "\n")
	if hold.Why != "" {
		detail = strings.TrimSpace(detail + "\n" + hold.Why)
	}
	if hold.Enforced {
		return []doctor.Finding{{Status: doctor.Good, Text: strings.TrimSuffix(hold.Text, "."), Detail: detail}}, nil
	}
	roots, err := scope.LockedRoots()
	if err == nil && len(roots) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Key: "unheld", Text: strings.TrimSuffix(hold.Text, "."), Detail: detail}}, nil
	}
	fix := ""
	switch {
	case skillsconfig.Hold(cfg) == skillsconfig.HoldOff:
		fix = "Set " + skillsconfig.LockHold + " to " + skillsconfig.HoldAll + ", so the operating system blocks every command from " +
			"modifying locked skills."
	case runtime.GOOS == "linux":
		fix = "Install util-linux and allow unprivileged user namespaces, or run a kernel that has Landlock."
	case runtime.GOOS == "darwin":
		fix = "Start icebath outside the sandbox it runs in."
	}
	if fix == "" {
		// Nothing the user can change on this operating system.
		return []doctor.Finding{{Status: doctor.Note, Key: "unheld", Text: strings.TrimSuffix(hold.Text, "."), Detail: detail}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Key: "unheld", Text: strings.TrimSuffix(hold.Text, "."), Detail: detail, Fix: fix}}, nil
}

// snapshots checks skill snapshots for unreadable folders and leftover backup copies from failed restores.
func (c checks) snapshots(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store := c.skills.Scope(cfg, "").Snapshots()
	unrestored, broken, err := store.Strays()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Skill snapshots cannot be read", Detail: doctor.Said(err),
			Key: "read", Fix: "Check folder " + store.Dir + " and its permissions."}}, nil
	}
	var out []doctor.Finding
	if len(unrestored) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "unrestored",
			Text:   "Snapshot restore left " + strs.Count(len(unrestored), "backup copy") + " behind",
			Detail: strings.Join(unrestored, "\n"),
			Fix:    "Move any needed files into the skills folder, then delete the backup copy. No other copy exists."})
	}
	if len(broken) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "broken",
			Text:   "Unreadable skill snapshot folders cannot be restored: " + strs.Count(len(broken), "folder"),
			Detail: strings.Join(broken, "\n"), Fix: "Delete those folders."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Skill snapshots are intact"})
	}
	return out, nil
}
