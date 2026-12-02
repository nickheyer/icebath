package terminals

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/security"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest the extensions of one profile take to start and list what their places left
const listWait = 30 * time.Second

type left struct {
	places *places
}

// What the places the extensions of every profile bring left on their services that outlives icebath, such as sandboxes kept in a cloud,
// each as its extension lists it: one that runs is stopped when the program goes, and what holds files goes with the data of its profile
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
				if err := guest.Call(listing, kind, item.Key, &protocolv1.TerminalLeft{}, &found, listWait); err != nil {
					out = append(out, uninstall.Leftover{Title: "What " + title + " left", Where: "The extension " + at.from, Part: uninstall.Data,
						Profile: name, Kept: "The extension did not list what its place left, so it could not be looked at: " + strs.Full(err.Error())})
					continue
				}
				for _, one := range found.GetLeftovers() {
					leftover := uninstall.Leftover{Title: cmp.Or(strings.TrimSpace(one.GetTitle()), "What "+title+" left"),
						Where: cmp.Or(strings.TrimSpace(one.GetWhere()), "The extension "+at.from), Part: uninstall.Data, Profile: name,
						Runs: one.GetRuns(), Kept: strings.TrimSpace(one.GetKept())}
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
	return []security.Check{{Name: "extensions.isolated", Title: "Places of extensions that skip approvals", Run: c.isolated}}
}

// Whether the profile's commands run in a place an extension brings that says it keeps them away from this computer, which has the
// agent's risky commands run there without asking on the extension's word alone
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
				Title: "Risky commands run without approval in a place an extension brings",
				About: "The agent's commands run in " + title + ", which the extension " + from + " says keeps them away from this computer, so " +
					"risky ones run there without asking you. Nothing but the extension's word keeps them away.",
				Fix: "Choose another place for the agent's commands in /sandbox, or remove the extension " + from + " in /extensions unless " +
					"you trust it."}}, nil
		}
	}
	return nil, nil
}
