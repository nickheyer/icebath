package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Whether the Python set of the runtime is installed whole for a profile with Relay on: missing, built with older pins, broken, or with
// files that are not what its install recorded; nothing for a profile with Relay off
func (c checks) runtime(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !runtimes.On(cfg) {
		return nil, nil
	}
	reinstall := func(ctx context.Context) (string, error) {
		if err := c.runtimes.Reinstall(ctx, cfg, nil); err != nil {
			return "", err
		}
		return "Installed the NeMo Relay runtime again.", nil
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
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay is on and can't be installed on this computer", Detail: unsupported,
			Fix: "Turn it off with /nemorelay off.", Key: "unsupported"}}, nil
	case packages.Absent:
		return []doctor.Finding{{Status: doctor.Fail, Text: "NeMo Relay is on and its runtime is not installed", Key: "missing",
			Fix: "Install NeMo Relay in /programs, or turn Relay on again with /nemorelay on, which installs it.", Repair: install}}, nil
	case packages.Broken:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The NeMo Relay runtime is installed and no longer runs", Key: "broken",
			Fix: "Install it again in /programs.", Repair: reinstall}}, nil
	case packages.Outdated:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The NeMo Relay runtime is installed with older pins than this icebath carries",
			Key: "outdated", Fix: "Install it again in /programs, which installs the pinned version.", Repair: reinstall}}, nil
	}
	wrong, err := c.runtimes.Verify()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The files of the NeMo Relay runtime can't be checked", Detail: doctor.Said(err),
			Fix: "Install it again in /programs.", Repair: reinstall, Key: "record"}}, nil
	}
	if len(wrong) > 0 {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Files of the NeMo Relay runtime are not what it installed",
			Detail: strs.Head(strings.Join(wrong, "; "), 400), Key: "changed",
			Fix: "Something changed the installed runtime. Install it again in /programs, and check who may write its folder.", Repair: reinstall}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The NeMo Relay runtime is installed whole as icebath pins it"}}, nil
}

// Whether the runtime of the profile runs: one that can't start and why, one that ended and waits to start again, one that ended often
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
		return "Started the NeMo Relay runtime again.", nil
	}
	standing := h.Standing()
	if standing.Phase == runtimes.Stopped {
		if err := h.Restart(ctx); err != nil {
			standing = h.Standing()
			return []doctor.Finding{{Status: doctor.Fail, Text: "The NeMo Relay runtime does not start", Detail: doctor.Said(err),
				Fix: "Read its log with /nemorelay log, then start it again with /nemorelay restart.", Repair: restart, Key: "start"}}, nil
		}
		standing = h.Standing()
	}
	var out []doctor.Finding
	switch standing.Phase {
	case runtimes.Broken:
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The NeMo Relay runtime can't start", Detail: standing.Why, Key: "broken",
			Fix: "Do what it says, then start it again with /nemorelay restart.", Repair: restart})
	case runtimes.Waiting:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The NeMo Relay runtime ended and starts again shortly", Detail: standing.Why,
			Key: "waiting", Fix: "Read its log with /nemorelay log. Sessions go on without Relay meanwhile.", Repair: restart})
	case runtimes.Installing, runtimes.Starting:
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The NeMo Relay runtime is starting", Key: "starting"})
	}
	if standing.Counts.Exits >= 3 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("The NeMo Relay runtime ended %d times since icebath started",
			standing.Counts.Exits), Key: "exits", Fix: "Read its log with /nemorelay log: a plugin that crashes it is the usual cause."})
	}
	if standing.Counts.Fallbacks > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: fmt.Sprintf("%s went on without NeMo Relay since icebath started",
			strs.Count(standing.Counts.Fallbacks, "call")), Key: "fallbacks",
			Fix: "Its screen in /nemorelay lists why. A plugin that holds calls longer than Plugin wait limit is the usual cause."})
	}
	if len(out) == 0 && standing.Phase == runtimes.Running {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The NeMo Relay runtime runs",
			Detail: fmt.Sprintf("NeMo Relay %s on Python %s, process %d", standing.Relay, standing.Python, standing.PID)})
	}
	return out, nil
}

// Whether the profile's plugins load: the plugins file there and readable, what the runtime found wrong with it, plugins that failed their
// checks, and an activation that failed or found another host holding the configuration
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
					Text: "NeMo Relay loaded the plugin " + plugin.Name + " although it is kept off, so its runtime is not used", Detail: from,
					Fix: "Take " + plugin.Name + " out of the plugins file that names it (" + strs.Filled(from, file) + "), or let it run with " +
						"/nemorelay run " + plugin.Name + ". Then start NeMo Relay again with /nemorelay restart."})
			}
			return out, nil
		}
		if standing.Stale {
			out = append(out, doctor.Finding{Status: doctor.Note, Key: "stale",
				Text: "The plugins file or the plugins kept off changed since NeMo Relay started",
				Fix:  "Start it again with /nemorelay restart so the plugins run as they are set now.",
				Repair: func(ctx context.Context) (string, error) {
					if err := h.Restart(ctx); err != nil {
						return "", err
					}
					return "Started NeMo Relay again with the plugins as they are set now.", nil
				}})
		}
	}
	if !fsx.IsFile(file) {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "No plugins file is there, so NeMo Relay runs no plugin of yours",
			Detail: file, Key: "file", Fix: "Write one on the NeMo Relay screen in /nemorelay, or name another file under Plugins file in the settings."})
	}
	validated, err := c.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "The NeMo Relay plugins can't be read", Detail: doctor.Said(err), Key: "read",
			Fix: "Correct the plugins file on the NeMo Relay screen in /nemorelay."}), nil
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
		out = append(out, doctor.Finding{Status: status, Text: "The plugins file says something NeMo Relay can't use", Detail: strings.Trim(where+": "+
			diagnostic.Message, ": "), Key: diagnostic.Code + ":" + where, Fix: "Correct the plugins file on the NeMo Relay screen in /nemorelay."})
	}
	for _, plugin := range validated.Plugins {
		if plugin.State != bridge.HeldFailed {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "A NeMo Relay plugin fails to load", Detail: plugin.Name + ": " + plugin.Failure,
			Key: "plugin:" + plugin.Name, Fix: "Install what the plugin needs or keep it off on the NeMo Relay screen in /nemorelay."})
	}
	if h := c.runtimes.Of(cfg); h != nil {
		switch activated := h.Standing().Plugins; activated.State {
		case bridge.Failed, bridge.Foreign:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The NeMo Relay plugins of this profile are not active", Detail: activated.Failure,
				Key: "activation:" + activated.State, Fix: "Correct the plugins file, then start NeMo Relay again with /nemorelay restart."})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The NeMo Relay plugins of this profile load"})
	}
	return out, nil
}
