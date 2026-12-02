package tools

import (
	"context"
	"strings"
	"time"

	"github.com/spf13/cast"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Wait of a dialog whose setting is zero, which the setting's zero speaks of
const defaultDialogTimeout = 5 * time.Minute

// How long the browser may take to start and answer, which its setting holds at five seconds at least
func commandTimeout(cfg *config.Config) time.Duration {
	return cfg.GetDuration(browserconfig.CommandTimeout)
}

// How long an unused session is kept, which its setting holds at thirty seconds at least
func inactivity(cfg *config.Config) time.Duration {
	return cfg.GetDuration(browserconfig.InactivityTimeout)
}

// Extra flags of every Chromium launch, one per item or per line of an item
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

// What a page's dialog gets and how long it waits for the agent
func dialogPolicy(cfg *config.Config) (string, time.Duration) {
	timeout := cfg.GetDuration(browserconfig.DialogTimeout)
	if timeout <= 0 {
		timeout = defaultDialogTimeout
	}
	policy := strings.TrimSpace(cfg.GetString(browserconfig.DialogPolicy))
	switch policy {
	case browserconfig.AutoDismiss, browserconfig.AutoAccept:
	default:
		policy = browserconfig.MustRespond
	}
	return policy, timeout
}

// Folder of the profile
func profileDir(cfg *config.Config) string { return cfg.ProfileDir(cfg.Profile()) }

// Folder browser code keeps its files in for every task, ~ expanded; empty for one per task
func execWorkspace(cfg *config.Config) string {
	return fsx.ExpandHome(strings.TrimSpace(cfg.GetString(browserconfig.ExecWorkspace)))
}

// Endpoint the profile attaches to without asking the network: a live /browser connect, else browser.cdp_url
func (r *registrant) overrideRaw(cfg *config.Config) string {
	if live := r.live.get(cfg.Profile()); live != "" {
		return live
	}
	return strings.TrimSpace(cfg.GetString(browserconfig.CDPURL))
}

// Endpoint the profile attaches to without asking the network as a person is told it: a live /browser connect as it was given, else
// browser.cdp_url as the settings write it, every ${NAME} kept rather than the value of the variable it names
func (r *registrant) shownRaw(cfg *config.Config) string {
	if shown := r.live.shown(cfg.Profile()); shown != "" {
		return shown
	}
	return strings.TrimSpace(cast.ToString(cfg.Written(browserconfig.CDPURL)))
}

// Endpoint the profile attaches to as a websocket address, found over HTTP when it names a debugging port
func (r *registrant) override(ctx context.Context, cfg *config.Config) string {
	raw := r.overrideRaw(cfg)
	if raw == "" {
		return ""
	}
	return resolveCDP(ctx, cfg.Getenv, raw, r.sayer(cfg))
}
