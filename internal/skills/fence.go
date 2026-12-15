package skills

import (
	"fmt"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/pkg/fence"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// fenced returns all protected paths for the profile: locked skill folders, the lock record, and skills metadata files.
// It returns nil when no skills are locked or Lock protection is Off. When the lock record is unreadable, all skill folders
// returned by LockedRoots are protected.
func (s *Scope) fenced() []string {
	if skillsconfig.Hold(s.Config) == skillsconfig.HoldOff {
		return nil
	}
	roots, err := s.LockedRoots()
	if err == nil && len(roots) == 0 {
		return nil
	}
	return s.fencedWith(roots)
}

// fencedWith returns the paths held for the locked folders roots: the folders, the lock record and the skills records.
func (s *Scope) fencedWith(roots map[string]string) []string {
	out := slices.Sorted(maps.Keys(roots))
	out = append(out, fsx.Resolved(s.usageFile()))
	return append(out, s.recordFiles()...)
}

// Fence registers the profile's currently locked paths with OS-level protection so child commands are denied writes immediately.
// Called on every lock record change.
func (s *Scope) Fence() {
	s.registry.shared().fenced.Store(s.Dir(), skillsconfig.Hold(s.Config))
	fence.Keep(s.Dir(), s.fenced())
}

// Fence holds the locked skills of cfg's profile in the operating system before anything is started for it.
func (r *Registry) Fence(cfg *config.Config) {
	r.Scope(cfg, "")
}

// fenceSeal registers the paths tracked by seal (including project-level locked folders discovered in active working directories).
// Passing a nil seal clears the seal's protected paths.
func (s *Scope) fenceSeal(seal *Seal) {
	owner, mode := s.Dir()+"\x00seal", skillsconfig.Hold(s.Config)
	// Apply any Lock protection setting change made since paths were last registered.
	if was, _ := s.registry.shared().fenced.Load(s.Dir()); was != mode {
		s.Fence()
	}
	if seal == nil || mode == skillsconfig.HoldOff {
		fence.Keep(owner, nil)
		return
	}
	fence.Keep(owner, s.fencedWith(seal.roots))
}

// LockHold describes the OS-level write protection active for a profile's locked skills.
type LockHold struct {
	// True when the operating system blocks writes immediately when a command attempts them
	Enforced bool
	// Summary sentence describing the active protection mechanism
	Text string
	// Caveats or side effects imposed by the active protection mechanism
	Limits []string
	// Reason protection is inactive or fell back to a weaker mechanism, or "" when full protection is active
	Why string
}

// noRoot describes the privilege-elevation limit imposed by Linux unprivileged filesystem isolation.
const noRoot = "While a skill is locked, commands cannot gain root privileges, so sudo and other privilege-switching programs fail."

// LockHold describes how locked skills are protected at the OS level for this profile,
// probing system capabilities if no command has run under isolation yet.
func (s *Scope) LockHold() LockHold {
	if skillsconfig.Hold(s.Config) == skillsconfig.HoldOff {
		return LockHold{Text: "Lock protection is Off, so the operating system does not block commands from modifying locked skills.",
			Limits: []string{"icebath still blocks commands it recognizes as writing to locked skills and restores any changes afterward."}}
	}
	state := fence.Read()
	hold := LockHold{Enforced: state.Mode != fence.None, Why: state.Why}
	switch state.Mode {
	case fence.Namespace:
		hold.Text = "Commands run with every locked skill mounted read-only, so neither the command nor its child processes can modify locked skills."
		hold.Limits = []string{noRoot}
	case fence.Landlock:
		hold.Text = fmt.Sprintf("Commands run under a Landlock ruleset (version %d), so neither the command nor its child processes can modify "+
			"locked skills.", state.Version)
		hold.Limits = []string{noRoot, "Commands also cannot add, remove, or rename entries directly in the folders above a locked skill, " +
			"such as your home folder, though icebath's file tools can still edit those folders."}
		if state.Version < 3 {
			hold.Limits = append(hold.Limits, "This kernel's Landlock version does not block truncate, so a command can still empty a locked file, "+
				"and icebath will restore it afterward.")
		}
	case fence.Sandbox:
		hold.Text = "Commands run under a sandbox profile that denies writes to locked skills, so neither the command nor its child processes " +
			"can modify locked skills."
		hold.Limits = []string{"Commands cannot start their own nested sandbox while a skill is locked."}
	case fence.Handles:
		hold.Text = "icebath keeps every locked file open so no program can modify, delete, or rename it while icebath is running."
		hold.Limits = []string{"That includes your own programs: unlock a skill to edit it outside icebath."}
	case fence.Flags:
		hold.Text = "Every locked file has the user-immutable flag set, so no program can modify, delete, or rename it until it is unlocked."
		hold.Limits = []string{"That includes your own programs: unlock a skill to edit it outside icebath.",
			"A program can clear the flag with chflags. icebath blocks commands it recognizes as doing so and reapplies the flag afterward."}
	default:
		hold.Text = "No OS-level mechanism is available on this machine to block commands from modifying locked skills."
		hold.Limits = []string{"icebath still blocks commands it recognizes as writing to locked skills and restores any changes afterward."}
	}
	if state.Fault != "" {
		hold.Limits = append(hold.Limits, state.Fault)
	}
	if (state.Mode == fence.Namespace || state.Mode == fence.Landlock) && skillsconfig.Hold(s.Config) == skillsconfig.HoldSudo {
		hold.Limits = append(hold.Limits, "Lock protection is set to Except sudo, so commands given a sudo password run without OS lock protection.")
	}
	return hold
}
