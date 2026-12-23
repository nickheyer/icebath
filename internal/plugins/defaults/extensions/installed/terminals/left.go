package terminals

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/security"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// listWait is the timeout for starting profile extensions and listing leftover sandboxes.
const listWait = 30 * time.Second

type left struct {
	places *places
}

// Leftovers returns remote resources (such as cloud sandboxes) created by profile extensions that outlive icebath.
func (l left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		settings := cfg.In(name)
		listing, cancel := context.WithTimeout(ctx, listWait)
		for _, guest := range l.places.host.Settled(listing, settings) {
			e := guest.Extension()
			for _, item := range extensions.Specs[protocolv1.TerminalBackend](guest) {
				if !item.Spec.GetLeftovers() {
					continue
				}
				at := site{extension: e.Name, key: item.Key, from: e.Title(), program: program(e)}
				title := cmp.Or(strings.TrimSpace(item.Spec.GetTitle()), item.Key)
				var found protocolv1.TerminalLeftovers
				if err := guest.Call(listing, kind(), item.Key, &protocolv1.TerminalLeft{}, &found, listWait); err != nil {
					log.Warn().Err(err).Str("profile", name).Str("extension", at.from).
						Msg("Failed to list extension sandboxes for uninstall")
					out = append(out, uninstall.Leftover{Title: title + " sandboxes", Where: at.from, Part: uninstall.Data, Profile: name,
						Kept: "Extension did not respond and was not checked."})
					continue
				}
				for _, one := range found.GetLeftovers() {
					leftover := uninstall.Leftover{Title: cmp.Or(strings.TrimSpace(one.GetTitle()), title+" sandbox"),
						Where: cmp.Or(strings.TrimSpace(one.GetWhere()), at.from), Part: uninstall.Data, Profile: name, Runs: one.GetRuns(),
						Kept: strings.TrimSpace(one.GetKept())}
					if one.GetRuns() {
						leftover.Part |= uninstall.Program
					}
					id := one.GetId()
					leftover.Remove = func(ctx context.Context) error {
						return l.places.call(ctx, settings, at, &protocolv1.TerminalRemove{Id: id}, nil, cleanupLimit)
					}
					out = append(out, leftover)
				}
			}
		}
		cancel()
	}
	return out
}

type checks struct {
	places *places
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "extensions.isolated", Title: "Extension terminals that skip approvals", Run: c.isolated}}
}

// isolated reports when the active terminal backend is an extension claiming host isolation, which skips command approvals.
func (c checks) isolated(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	chosen := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	for _, guest := range c.places.host.Known(cfg.Profile()) {
		for _, item := range extensions.Specs[protocolv1.TerminalBackend](guest) {
			spec := item.Spec
			name := strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetName(), item.Key)))
			if name != chosen || !spec.GetIsolated() || strings.TrimSpace(spec.GetMount()) != "" {
				continue
			}
			title, from := cmp.Or(strings.TrimSpace(spec.GetTitle()), name), guest.Extension().Title()
			return []security.Finding{{Key: guest.Extension().Name + "/" + name, Severity: security.Medium,
				Title: "Risky commands run without approval in extension terminal",
				About: "Agent commands run in " + title + ", which extension " + from + " claims is isolated from this host, so " +
					"risky commands run there without confirmation. Isolation relies solely on the extension's claim.",
				Fix: "Choose another terminal backend with /sandbox, or remove extension " + from + " with /extensions remove " +
					guest.Extension().Name + " unless you trust it."}}, nil
		}
	}
	return nil, nil
}
