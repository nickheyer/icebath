package install

import (
	_ "embed"
	"strings"
	"sync"
)

// Helper scripts embedded here are shared between the built-in service installer and the Nix
// modules under nix/, keeping both definitions identical.

// agentScript is the JXA wrapper run via osascript by the macOS launchd agent (see wrapped and
// launchd-agent.js). Also read directly by nix/homeManagerModules.nix.
//
//go:embed launchd-agent.js
var agentScript string

// reaperScript is a single-line shell snippet run by systemd ExecStopPost inside single quotes
// (so it omits inline comments). It reads /proc/self/cgroup and kills any remaining processes
// inside the .service unit's cgroup (see cgroupReaper and nix/common.nix).
//
//go:embed cgroup-reaper.sh
var reaperScript string

// cgroupReaper returns the systemd ExecStopPost directive that kills orphan processes left in the unit
// cgroup after the server exits so they cannot block the next start. It runs reaperScript via
// /bin/sh (never icebath), targets only .service cgroups, escapes "$" as "$$" for systemd, and
// uses a leading "-" so cleanup failures do not fail unit stop. Shared with nix/common.nix. The
// directive is built from reaperScript on first use.
var cgroupReaper = sync.OnceValue(func() string {
	return "-/bin/sh -c '" + strings.ReplaceAll(strings.TrimSpace(reaperScript), "$", "$$") + "'"
})
