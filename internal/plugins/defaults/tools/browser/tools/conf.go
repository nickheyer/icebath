package tools

import (
	"context"
	"strings"
	"time"

	"github.com/spf13/cast"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// commandTimeout returns the configured browser startup and command timeout.
func commandTimeout(cfg *config.Config) time.Duration {
	return cfg.GetDuration(browserconfig.CommandTimeout)
}

// inactivity returns the configured idle session timeout.
func inactivity(cfg *config.Config) time.Duration {
	return cfg.GetDuration(browserconfig.InactivityTimeout)
}

// chromiumArgs returns extra Chromium launch flags split across items and lines.
func chromiumArgs(cfg *config.Config) []string {
	var out []string
	for _, item := range cfg.GetStringSlice(browserconfig.ChromiumArgs) {
		for _, line := range strings.Split(item, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

func lightpanda(cfg *config.Config) bool {
	return strings.ToLower(strings.TrimSpace(cfg.GetString(browserconfig.Engine))) == browserconfig.Lightpanda
}

func headed(cfg *config.Config) bool          { return cfg.GetBool(browserconfig.Headed) }
func localForPrivate(cfg *config.Config) bool { return cfg.GetBool(browserconfig.LocalForPrivate) }
func realProfile(cfg *config.Config) bool     { return cfg.GetBool(browserconfig.UseRealProfile) }
func privateURLs(cfg *config.Config) bool     { return cfg.GetBool(browserconfig.PrivateURLs) }
func tabMarker(cfg *config.Config) bool       { return cfg.GetBool(browserconfig.TabMarker) }

// dialogPolicy returns the configured JS dialog policy and response timeout.
func dialogPolicy(cfg *config.Config) (string, time.Duration) {
	timeout := cfg.GetDuration(browserconfig.DialogTimeout)
	policy := strings.TrimSpace(cfg.GetString(browserconfig.DialogPolicy))
	switch policy {
	case browserconfig.AutoDismiss, browserconfig.AutoAccept:
	default:
		policy = browserconfig.MustRespond
	}
	return policy, timeout
}

// profileDir returns the active profile directory.
func profileDir(cfg *config.Config) string { return cfg.ProfileDir(cfg.Profile()) }

// execWorkspace returns the configured shared browser_exec workspace directory, or "" for per-task directories.
func execWorkspace(cfg *config.Config) string {
	return fsx.ExpandHome(strings.TrimSpace(cfg.GetString(browserconfig.ExecWorkspace)))
}

// overrideRaw returns the unexpanded CDP override endpoint from /browser connect or browser.cdp_url.
func (r *registrant) overrideRaw(cfg *config.Config) string {
	if live := r.live.get(cfg.Profile()); live != "" {
		return live
	}
	return strings.TrimSpace(cfg.GetString(browserconfig.CDPURL))
}

// shownRaw returns the display form of the CDP override endpoint, preserving ${NAME} variable references.
func (r *registrant) shownRaw(cfg *config.Config) string {
	if shown := r.live.shown(cfg.Profile()); shown != "" {
		return shown
	}
	return strings.TrimSpace(cast.ToString(cfg.Written(browserconfig.CDPURL)))
}

// override returns the resolved WebSocket CDP endpoint for the profile.
func (r *registrant) override(ctx context.Context, cfg *config.Config) string {
	raw := r.overrideRaw(cfg)
	if raw == "" {
		return ""
	}
	return resolveCDP(ctx, cfg.Getenv, raw, r.sayer(cfg))
}
