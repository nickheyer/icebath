package terminals

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// envLimit bounds how long one extension may take to give a session's variables before the command starts without them.
const envLimit = 2 * time.Second

// sessionEnv gives the commands of a session the variables extensions resolve for it.
type sessionEnv struct {
	host *extensions.Extensions
	// Terminal registry the value is registered on, whose host knows the credentials the profile withholds from commands.
	terminals *terminal.Registry
	mu        sync.Mutex
	// declared holds every name declared per profile, kept past the extension's stop: a shell snapshot taken while a value was set may hold
	// it, so the name stays out of snapshots for the life of the process.
	declared map[string]map[string]bool
}

// Backends returns nil because session variables add no backend.
func (*sessionEnv) Backends() []terminal.Backend { return nil }

// envKey returns the environment key of name: Windows keeps its environment upper-cased and case-insensitive.
func envKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// reserved reports whether name is a variable an extension may never set for a session's commands: icebath's own, every variable that
// controls program startup, file locations, or security policy (loader and interpreter hooks such as LD_PRELOAD, BASH_ENV, and
// NODE_OPTIONS, command and editor overrides, and the variables plugins declare as deciding how processes launch), the shared machine
// variables that decide which programs run and where (PATH, HOME, SHELL, and the like), so a sandboxed extension cannot turn this grant
// into running code of its choosing, and the credentials the profile withholds from every command, which no extension may put back.
func (s *sessionEnv) reserved(cfg *config.Config, name string) bool {
	if strings.HasPrefix(strings.ToUpper(name), "ICEBATH_") || cfg.Controls(name) || terminal.MachineWide(name) {
		return true
	}
	host := s.terminals.Host()
	return host != nil && len(host.Consumed(cfg, []string{name})) > 0
}

// claim is one extension's declaration of session variables.
type claim struct {
	guest *extensions.Guest
	key   string
	names []string
}

// claims returns the running extensions' declarations in cfg's profile, one extension per name: a name another extension already holds is
// refused for the later one and logged, never shared silently.
func (s *sessionEnv) claims(cfg *config.Config) []claim {
	held := map[string]string{}
	var out []claim
	for _, guest := range s.host.Running(cfg.Profile()) {
		e := guest.Extension()
		for _, item := range extensions.Specs[protocolv1.SessionEnv](guest) {
			var names []string
			for _, raw := range item.Spec.GetNames() {
				name := envKey(strings.TrimSpace(raw))
				switch holder, taken := held[name]; {
				case !config.EnvName(name) || s.reserved(cfg, name):
					log.Warn().Str("extension", e.Name).Str("variable", name).Msg("Session variable is reserved and was not registered")
					continue
				case taken && holder != e.Name:
					log.Warn().Str("extension", e.Name).Str("variable", name).Str("holder", holder).
						Msg("Session variable is already registered by another extension")
					continue
				}
				held[name] = e.Name
				names = append(names, name)
			}
			if len(names) > 0 {
				out = append(out, claim{guest: guest, key: item.Key, names: names})
			}
		}
	}
	s.mu.Lock()
	known := s.declared[cfg.Profile()]
	if known == nil {
		known = map[string]bool{}
		s.declared[cfg.Profile()] = known
	}
	for name := range held {
		known[name] = true
	}
	s.mu.Unlock()
	return out
}

// SessionNames returns every variable name extensions declared in cfg's profile during this process, those of stopped extensions included,
// so none is baked into or restored from a shared shell snapshot.
func (s *sessionEnv) SessionNames(cfg *config.Config) []string {
	s.claims(cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for name := range s.declared[cfg.Profile()] {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// SessionSupplies returns the variables extensions give session's next command: values to set, and names to remove. An extension that
// fails or answers late contributes nothing, and names it did not declare are ignored. A later extension's value wins only for names it
// holds, which no other extension can.
func (s *sessionEnv) SessionSupplies(ctx context.Context, cfg *config.Config, session string) (map[string]string, []string) {
	set := map[string]string{}
	var unset []string
	if session == "" {
		return set, nil
	}
	for _, c := range s.claims(cfg) {
		var values protocolv1.SessionEnvValues
		ask, cancel := context.WithTimeout(ctx, envLimit)
		err := c.guest.Ask(ask, extensions.KindOf(&protocolv1.SessionEnv{}), c.key, &protocolv1.SessionEnvAsk{Session: session}, &values,
			envLimit)
		cancel()
		if err != nil {
			log.Warn().Str("extension", c.guest.Extension().Name).Str("session", session).Err(err).Msg("Session variable resolver failed")
			continue
		}
		for name, value := range values.GetValues() {
			if name = envKey(name); slices.Contains(c.names, name) {
				set[name] = value
				unset = slices.DeleteFunc(unset, func(other string) bool { return other == name })
			}
		}
		for _, name := range values.GetUnset() {
			if name = envKey(name); slices.Contains(c.names, name) {
				delete(set, name)
				if !slices.Contains(unset, name) {
					unset = append(unset, name)
				}
			}
		}
	}
	return set, unset
}
