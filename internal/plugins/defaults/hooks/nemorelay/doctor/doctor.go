package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	runtimes *runtimes.Runtimes
}

func Register(registry *doctor.Registry, rt *runtimes.Runtimes) {
	registry.Register(checks{runtimes: rt})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "nemorelay.runtime", Title: "NeMo Relay runtime", Area: doctor.AreaExtensions, Order: 70, Run: c.runtime},
		{Name: "nemorelay.host", Title: "NeMo Relay", Area: doctor.AreaExtensions, Order: 71, Limit: time.Minute, Run: c.host},
		{Name: "nemorelay.plugins", Title: "NeMo Relay plugins", Area: doctor.AreaExtensions, Order: 72, Limit: time.Minute, Run: c.plugins},
	}
}

// runtime checks whether the NeMo Relay Python environment is installed and matches pinned files.
func (c checks) runtime(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !runtimes.On(cfg) {
		return nil, nil
	}
	reinstall := func(ctx context.Context) (string, error) {
		if err := c.runtimes.Reinstall(ctx, cfg, nil); err != nil {
			return "", err
		}
		return "Reinstalled the NeMo Relay runtime.", nil
	}
	install := func(ctx context.Context) (string, error) {
		if _, err := c.runtimes.Install(ctx, cfg, nil); err != nil {
			return "", err
		}
		return "Installed the NeMo Relay runtime.", nil
	}
	standing, unsupported := c.runtimes.Installed()
	switch standing {
	case packages.Unsupported:
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay is enabled but unsupported on this computer", Detail: unsupported,
			Fix: "Disable it with /nemorelay off.", Key: "unsupported"}}, nil
	case packages.Absent:
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay is enabled, but its runtime is not installed", Key: "missing",
			Fix: "Install the runtime with /nemorelay on.", Repair: install}}, nil
	case packages.Broken:
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay runtime is installed but broken", Key: "broken",
			Fix: "Reinstall it with /nemorelay reinstall.", Repair: reinstall}}, nil
	case packages.Outdated:
		return []doctor.Finding{{Status: doctor.Warn, Text: "NeMo Relay runtime was installed with older pinned dependencies",
			Key: "outdated", Fix: "Reinstall it with /nemorelay reinstall to update it to the pinned version.", Repair: reinstall}}, nil
	}
	wrong, err := c.runtimes.Verify()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Failed to verify NeMo Relay runtime files", Detail: doctor.Said(err),
			Fix: "Reinstall it with /nemorelay reinstall.", Repair: reinstall, Key: "record"}}, nil
	}
	if len(wrong) > 0 {
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay runtime files were modified after installation",
			Detail: strings.Join(wrong, ", "), Key: "changed",
			Fix: "Reinstall it with /nemorelay reinstall, and check who can write to its folder.", Repair: reinstall}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "NeMo Relay runtime is installed at the pinned version"}}, nil
}

// host checks whether the profile's NeMo Relay runtime process is running cleanly.
func (c checks) host(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !runtimes.On(cfg) {
		return nil, nil
	}
	h := c.runtimes.Of(cfg)
	if h == nil {
		return nil, nil
	}
	restart := func(ctx context.Context) (string, error) {
		if err := h.Restart(ctx); err != nil {
			return "", err
		}
		return "Restarted the NeMo Relay runtime.", nil
	}
	standing := h.Standing()
	if standing.Phase == runtimes.Stopped {
		if err := h.Restart(ctx); err != nil {
			standing = h.Standing()
			return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay runtime failed to start", Detail: doctor.Said(err),
				Fix: "Inspect logs with /nemorelay log, then run /nemorelay restart.", Repair: restart, Key: "start"}}, nil
		}
		standing = h.Standing()
	}
	var out []doctor.Finding
	switch standing.Phase {
	case runtimes.Broken:
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "NeMo Relay runtime cannot start", Detail: standing.Why, Key: "broken",
			Fix: "Resolve what the detail names, then run /nemorelay restart.", Repair: restart})
	case runtimes.Waiting:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "NeMo Relay runtime exited and is waiting to restart", Detail: standing.Why,
			Key: "waiting", Fix: "Inspect logs with /nemorelay log. Sessions continue without Relay meanwhile.", Repair: restart})
	case runtimes.Installing, runtimes.Starting:
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "NeMo Relay runtime is starting", Key: "starting"})
	}
	if standing.Counts.Exits >= 3 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("NeMo Relay runtime exited %d times since startup",
			standing.Counts.Exits), Key: "exits", Fix: "Inspect logs with /nemorelay log to check for crashing plugins."})
	}
	if standing.Counts.Fallbacks > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: fmt.Sprintf("%s bypassed NeMo Relay since startup",
			strs.Count(standing.Counts.Fallbacks, "call")), Key: "fallbacks",
			Fix: "Run /nemorelay for details. Plugins that take longer than Plugin timeout are the usual cause."})
	}
	if len(out) == 0 && standing.Phase == runtimes.Running {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "NeMo Relay runtime is running",
			Detail: fmt.Sprintf("NeMo Relay %s on Python %s, process %d", standing.Relay, standing.Python, standing.PID)})
	}
	return out, nil
}

// plugins validates plugins.toml configuration and checks for failed or refused plugins.
func (c checks) plugins(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !runtimes.On(cfg) {
		return nil, nil
	}
	file := runtimes.PluginsFile(cfg)
	var out []doctor.Finding
	if h := c.runtimes.Of(cfg); h != nil {
		standing := h.Standing()
		if standing.Plugins.State == bridge.Refused {
			from := strings.Join(standing.Plugins.Report.Paths, ", ")
			for _, plugin := range standing.Plugins.Plugins {
				if plugin.State != bridge.HeldRefused {
					continue
				}
				out = append(out, doctor.Finding{Status: doctor.Fail, Key: "refused:" + plugin.Name,
					Text: "NeMo Relay loaded disabled plugin " + plugin.Name + ", so its runtime is inactive", Detail: from,
					Fix: "Remove " + plugin.Name + " from " + strs.Filled(from, file) + ", or re-enable it with /nemorelay run " +
						plugin.Name + ", then run /nemorelay restart."})
			}
			return out, nil
		}
		if standing.Stale {
			out = append(out, doctor.Finding{Status: doctor.Note, Key: "stale",
				Text: "The plugins file or the plugins disabled for this profile changed since NeMo Relay started",
				Fix:  "Run /nemorelay restart to apply them.",
				Repair: func(ctx context.Context) (string, error) {
					if err := h.Restart(ctx); err != nil {
						return "", err
					}
					return "Restarted NeMo Relay with the updated plugin configuration.", nil
				}})
		}
	}
	if !fsx.IsFile(file) {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "No plugins file was found, so no plugins run",
			Detail: file, Key: "file", Fix: "Create the plugins file at " + file + ", or point Plugins file in NeMo Relay settings at another one."})
	}
	validated, err := c.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "Failed to validate NeMo Relay plugins", Detail: doctor.Said(err), Key: "read",
			Fix: "Inspect logs with /nemorelay log, fix the plugins file at " + file + ", then run /nemorelay restart."}), nil
	}
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		status := doctor.Warn
		if diagnostic.Level == "error" {
			status = doctor.Fail
		}
		if diagnostic.Code == "plugin.configuration_inherited" {
			continue
		}
		where := strings.Trim(diagnostic.Component+" "+diagnostic.Field, " ")
		out = append(out, doctor.Finding{Status: status, Text: "Invalid NeMo Relay plugins configuration", Detail: strings.Trim(where+": "+
			diagnostic.Message, ": "), Key: diagnostic.Code + ":" + where,
			Fix: "Fix the plugins file at " + file + ", then check it with /nemorelay plugins."})
	}
	for _, plugin := range validated.Plugins {
		if plugin.State != bridge.HeldFailed {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "NeMo Relay plugin failed to load", Detail: plugin.Name + ": " + plugin.Failure,
			Key: "plugin:" + plugin.Name, Fix: "Install the plugin's dependencies, or disable it with /nemorelay keep " + plugin.Name + "."})
	}
	if h := c.runtimes.Of(cfg); h != nil {
		switch activated := h.Standing().Plugins; activated.State {
		case bridge.Failed, bridge.Foreign:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "NeMo Relay plugins are inactive", Detail: activated.Failure,
				Key: "activation:" + activated.State, Fix: "Fix the plugins file at " + file + ", then run /nemorelay restart."})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "NeMo Relay plugins loaded"})
	}
	return out, nil
}
