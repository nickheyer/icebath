package extensions

import (
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// keeper implements terminal.EnvKeeper to withhold private extension environment variables from agent commands.
type keeper struct {
	host *Extensions
	mu   sync.Mutex
	// Cached withheld variables per extension directory and name; preserved across transient manifest parse errors.
	last map[string]map[string][]string
}

func (*keeper) Backends() []terminal.Backend { return nil }

// Withholds returns environment variable names declared by profile extensions that must be hidden from child commands.
// Variables from private kinds or secret settings remain withheld even when disabled, while public profile settings and host vars stay visible.
func (k *keeper) Withholds(cfg *config.Config) []string {
	h := k.host
	var private []Kind
	for _, kind := range h.Kinds() {
		if kind.Private {
			private = append(private, kind)
		}
	}
	folder := Folder(cfg)
	k.mu.Lock()
	before := k.last[folder]
	k.mu.Unlock()
	held := map[string][]string{}
	var names []string
	for _, e := range h.installed(cfg, false) {
		held[e.Name] = before[e.Name]
		if e.Manifest != nil {
			held[e.Name] = e.Manifest.withheld(h.bringsAny(e, private))
		}
		names = append(names, held[e.Name]...)
	}
	k.mu.Lock()
	k.last[folder] = held
	k.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	open := opened(cfg, names)
	for name := range h.terminal.Supplies(cfg) {
		open[strings.ToUpper(name)] = true
	}
	for _, name := range []string{nameVariable, dirVariable, dataVariable} {
		open[name] = true
	}
	names = slices.DeleteFunc(names, func(name string) bool { return open[strings.ToUpper(name)] || terminal.MachineWide(name) })
	slices.Sort(names)
	return slices.Compact(names)
}

// bringsAny reports whether e declares or has offered to register any of the given kinds.
func (h *Extensions) bringsAny(e *Extension, kinds []Kind) bool {
	offered := h.Offers(e)
	return slices.ContainsFunc(kinds, func(kind Kind) bool {
		if kind.Grant != "" {
			return slices.Contains(e.Manifest.Grants.Kinds, kind.Grant)
		}
		return slices.ContainsFunc(offered, func(registration *protocolv1.Registration) bool {
			return registration.GetKey() != "" && string(registration.GetSpec().MessageName()) == kind.Name()
		})
	})
}

// opened returns uppercase variable names among names that belong to non-secret, non-private built-in settings.
func opened(cfg *config.Config, names []string) map[string]bool {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[strings.ToUpper(name)] = true
	}
	out := map[string]bool{}
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				continue
			}
			for _, variable := range setting.Env {
				if upper := strings.ToUpper(variable); wanted[upper] && !out[upper] && cfg.Fixed(setting.Key) {
					out[upper] = true
				}
			}
		}
	}
	return out
}
