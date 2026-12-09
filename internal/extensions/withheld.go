package extensions

import (
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// The extensions of a profile as the terminal host reads them: no backends of their own, and the variables they declare as their own that
// no command of the profile gets, as upstream keeps from every command the variables a platform plugin a user installed declares
type keeper struct {
	host *Extensions
	mu   sync.Mutex
	// What each extension kept the last time its manifest was read, by the folder of its profile and its name, which an extension whose
	// manifest can't be read keeps still: a read that failed never hands a command what a good one kept
	last map[string]map[string][]string
}

func (*keeper) Backends() []terminal.Backend { return nil }

// Variables the extensions of the profile's folder declare as their own that no command gets: those each one needs, reads when they are
// set or has its settings read, of every extension that brings a private kind, and any whose declaration keeps it. Whether an extension is
// on does not matter, as a chat app of icebath's own keeps its variables while it is off, one whose manifest can't be read keeps what it
// kept before, and one removed keeps nothing. A manifest never takes a variable icebath declares itself, so each one a fixed setting
// leaves to commands, every program needs, a registrant of the terminal hands the commands or the host sets for an extension's program
// stays as it is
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

// Whether the extension brings one of the kinds: one of trust its manifest grants, or another its code offered to register since icebath
// started, whether it runs now or not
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

// Variables among the names, in capitals, that a fixed setting of the profile reads and leaves to commands: one of icebath's own settings
// that is neither Secret nor Private, such as the Google Cloud project that programs of the user's own read too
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
