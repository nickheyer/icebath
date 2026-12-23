package terminal

import (
	"path"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// LocalTenant is the tenant of a profile that runs on its own computer.
const LocalTenant = "local"

// sandboxPrefix starts every hosted sandbox key, so a hosted environment never shares a key with a session environment.
const sandboxPrefix = "sandbox:"

// Scope names the tenant and agent a hosted profile serves. The agent is the profile, so all of a profile's sessions share one
// sandbox and two profiles never do, even under one tenant.
type Scope struct {
	Tenant string
	Agent  string
}

// Hosted returns the hosted scope of cfg's profile, or false when the profile runs on this computer.
func Hosted(cfg *config.Config) (Scope, bool) {
	if cfg == nil {
		return Scope{}, false
	}
	tenant := strings.TrimSpace(cfg.GetString(terminalconfig.HostedTenant))
	if tenant == "" || tenant == LocalTenant {
		return Scope{}, false
	}
	return Scope{Tenant: tenant, Agent: cfg.Profile()}, true
}

// Key returns the environment key of the scope's sandbox. Each part is percent-encoded, so no two scopes share a key.
func (s Scope) Key() string {
	return sandboxPrefix + escapeAll(s.Tenant) + "/" + escapeAll(s.Agent)
}

// escapeAll percent-encodes every byte of s outside the URL unreserved set.
func escapeAll(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// SandboxKey returns the hosted sandbox key of cfg's profile, or "" when the profile runs on this computer.
func SandboxKey(cfg *config.Config) string {
	if scope, ok := Hosted(cfg); ok {
		return scope.Key()
	}
	return ""
}

// isSandboxKey reports whether key names a hosted sandbox.
func isSandboxKey(key string) bool {
	return strings.HasPrefix(key, sandboxPrefix)
}

// LexicalPath returns the form a host path policy (credential deny lists, protected files) judges p by in a hosted profile: its
// lexical normal form. The path names a file in the agent's sandbox, so this computer's symlinks, and whether the path exists here,
// say nothing about it, and resolving it here would stat a path the agent chose. It returns false outside a hosted profile, where the
// caller keeps its host resolution.
func LexicalPath(cfg *config.Config, p string) (string, bool) {
	if _, ok := Hosted(cfg); !ok {
		return "", false
	}
	if p == "" {
		p = "."
	}
	return path.Clean(strings.ReplaceAll(p, `\`, "/")), true
}

// HostedRequiredError reports that a hosted profile reached a backend that runs on this computer, or one whose environment lacks the
// hosted operation interface.
type HostedRequiredError struct {
	Tenant  string
	Backend string
	// Operations the environment lacks, or empty when the backend does not serve hosted agents at all.
	Missing []string
}

func (e *HostedRequiredError) Error() string {
	if len(e.Missing) > 0 {
		return "The " + e.Backend + " sandbox cannot serve a hosted profile because it is missing " + strs.And(e.Missing) +
			". Choose a sandbox that supports hosting in /sandbox."
	}
	return "This profile is hosted for " + e.Tenant + ", so its commands run only in a remote sandbox that supports hosting. " + e.Backend +
		" does not support hosting, so choose a sandbox that does in /sandbox."
}

// hostedReady checks that env implements the hosted operation interface: an idle sandbox is suspended rather than destroyed, long-lived
// processes run inside it, and file tools never reach its files through this computer.
func hostedReady(scope Scope, backend Backend, env Environment) error {
	var missing []string
	if _, ok := env.(Stopper); !ok {
		missing = append(missing, "idle suspend")
	}
	if _, ok := env.(Processor); !ok {
		missing = append(missing, "long-lived processes")
	}
	if env.HostFiles() {
		missing = append(missing, "file isolation from this computer")
	}
	if len(missing) == 0 {
		return nil
	}
	return &HostedRequiredError{Tenant: scope.Tenant, Backend: backend.Name, Missing: missing}
}
