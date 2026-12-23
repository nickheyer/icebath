package tools

import (
	"maps"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// clientBehaviour lists client environment variables that override session behavior (e.g., system prompt or provider).
	clientBehaviour = []string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT", "ICEBATH_PREFILL_MESSAGES_FILE", "ICEBATH_INFERENCE_PROVIDER", "ICEBATH_ENABLE_PROJECT_PLUGINS"}
	// hostBehaviour lists behavior variables referencing local client paths; retained only for local clients.
	hostBehaviour = []string{"ICEBATH_PREFILL_MESSAGES_FILE", "ICEBATH_ENABLE_PROJECT_PLUGINS"}
	// toolchainNames and toolchainPrefixes identify toolchain variables forwarded from local clients.
	toolchainNames    = []string{"PATH", "VIRTUAL_ENV", "GOPATH", "GOROOT", "CARGO_HOME", "RUSTUP_HOME", "JAVA_HOME"}
	toolchainPrefixes = []string{"CONDA_", "NODE_", "NVM_", "PYENV_"}
	// credentialFragments lists uppercase substrings marking secret variable names (PASS is omitted to avoid BYPASS_CACHE, COMPASS_DIR, etc.).
	credentialFragments = []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "PASSWD", "AUTH", "DSN", "WEBHOOK", "CREDS", "BEARER", "APIKEY",
		"COOKIE"}
)

// ClientMaxNames and ClientMaxChars cap the variable count and the code points across names and values a session takes from a
// client's environment.
const (
	ClientMaxNames = 256
	ClientMaxChars = 256 * 1024
)

// ErrClient reports that a client environment exceeded the session variable or character limit.
var ErrClient error = clientLimit{}

// clientLimit is the type of ErrClient. Its message names both limits.
type clientLimit struct{}

func (clientLimit) Error() string {
	return "Shell environment exceeds the session limit of " + strs.Count(ClientMaxNames, "variable") + " and " +
		strs.Counted(ClientMaxChars, "characters") + " in total, so all variables were ignored."
}

// SecretEnvName reports whether a variable name matches a credential pattern using full Unicode uppercase folding (e.g., ß -> SS).
func SecretEnvName(name string) bool {
	return credential(name, credentialFragments)
}

// credential reports whether name (under full Unicode uppercasing) contains any fragment.
func credential(name string, fragments []string) bool {
	upper := fullUpper(name)
	return slices.ContainsFunc(fragments, func(fragment string) bool { return strings.Contains(upper, fragment) })
}

// fullUpper applies full Unicode uppercasing (e.g., ß -> SS), leaving invalid UTF-8 bytes unchanged.
func fullUpper(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(s)
		}
	}
	return strings.ToUpper(s)
}

// codePoints counts Unicode code points in s (counting valid runes, three-byte lone surrogates, and raw bytes once each).
func codePoints(s string) int {
	count := 0
	for i := 0; i < len(s); count++ {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 && i+3 <= len(s) && s[i] == 0xed && s[i+1] >= 0xa0 && s[i+1] <= 0xbf && s[i+2] >= 0x80 &&
			s[i+2] <= 0xbf {
			size = 3
		}
		i += size
	}
	return count
}

// names is how a system compares variable names: exactly, or, where fold is set, without regard to letter case, the way Windows does.
type names struct {
	fold bool
}

// system compares variable names as the server's own system does. Every name the session's commands see, and every name of the client
// environment the rules keep, is compared by it, so a Windows client's Path is the PATH the rules name.
var system = names{fold: runtime.GOOS == "windows"}

// FoldsNames reports whether the server's system compares variable names without regard to letter case, as Windows does, so a client
// that keeps its environment by ClientRules compares them the same way.
func FoldsNames() bool { return system.fold }

// same reports whether a and b name one variable.
func (n names) same(a, b string) bool {
	return a == b || n.fold && strings.EqualFold(a, b)
}

// in returns the entry of list that names the variable name, and whether there is one.
func (n names) in(list []string, name string) (string, bool) {
	if slices.Contains(list, name) {
		return name, true
	}
	for _, listed := range list {
		if n.same(listed, name) {
			return listed, true
		}
	}
	return "", false
}

// starts reports whether the variable name starts with prefix.
func (n names) starts(name, prefix string) bool {
	return len(name) >= len(prefix) && n.same(name[:len(prefix)], prefix)
}

// prefixed reports whether the variable name starts with one of prefixes.
func (n names) prefixed(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return n.starts(name, prefix) })
}

// drop deletes from env every variable that is name, in any spelling n takes for the same.
func (n names) drop(env map[string]string, name string) {
	for held := range env {
		if n.same(held, name) {
			delete(env, held)
		}
	}
}

// ClientRules returns the rules a session keeps a client's environment by: the behaviour variables, and for a client on the server's
// computer the toolchain variables and the extra names, never a secret. A client keeps its environment by them before it sends it, so
// what it sends is what the session keeps, within the session's limits. The rules hold a snapshot of the credential fragments.
func ClientRules(local bool, extra []string) *Client {
	return clientRules(local, extra, system)
}

// clientRules returns the rules ClientRules returns, an extra name that n takes for one already listed leaving the list as it is.
func clientRules(local bool, extra []string, n names) *Client {
	rules := &Client{Local: local, Behaviour: []string{}, Names: []string{}, Prefixes: []string{}, Secret: slices.Clone(credentialFragments)}
	for _, name := range clientBehaviour {
		if _, host := n.in(hostBehaviour, name); local || !host {
			rules.Behaviour = append(rules.Behaviour, name)
		}
	}
	if !local {
		return rules
	}
	for _, name := range append(slices.Clone(toolchainNames), extra...) {
		if name = strings.TrimSpace(name); name != "" {
			if _, listed := n.in(rules.Names, name); !listed {
				rules.Names = append(rules.Names, name)
			}
		}
	}
	slices.Sort(rules.Names)
	rules.Prefixes = slices.Clone(toolchainPrefixes)
	return rules
}

// travels reports whether a variable may pass into command environments (not a secret and not ICEBATH_*).
func travels(name string, fragments []string, n names) bool {
	if fragments == nil {
		fragments = credentialFragments
	}
	return !credential(name, fragments) && !n.starts(name, "ICEBATH_")
}

// kept reports whether c retains variable name (behavior variables always, toolchain and extra names when not a secret), and the name
// it is kept under: the rules' spelling when they list it, its own spelling otherwise.
func (c *Client) kept(name string, n names) (string, bool) {
	if listed, ok := n.in(c.Behaviour, name); ok {
		return listed, true
	}
	if !travels(name, c.Secret, n) {
		return "", false
	}
	if listed, ok := n.in(c.Names, name); ok {
		return listed, true
	}
	return name, n.prefixed(name, c.Prefixes)
}

// CheckClient returns ErrClient if variables exceeds 256 entries or 262,144 total code points across keys and values.
func CheckClient(variables map[string]string) error {
	if len(variables) > ClientMaxNames {
		return ErrClient
	}
	total := 0
	for name, value := range variables {
		total += codePoints(name) + codePoints(value)
	}
	if total > ClientMaxChars {
		return ErrClient
	}
	return nil
}

// Kept returns the subset of variables allowed by c, or all entries if c is nil. A variable the rules list is kept under the rules'
// spelling. When one variable comes in two spellings, the one whose own name is the name it is kept under stays, else the first in
// byte order, the rule ClientEnvRulesResponse.any_case gives a client, and the order the map is read in changes nothing.
func (c *Client) Kept(variables map[string]string) map[string]string {
	return c.keptOf(variables, system)
}

// keptOf returns what Kept returns, with variable names compared by n.
func (c *Client) keptOf(variables map[string]string, n names) map[string]string {
	out := make(map[string]string, len(variables))
	from := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		key, ok := name, c == nil
		if c != nil {
			key, ok = c.kept(name, n)
		}
		if !ok {
			continue
		}
		// Of the spellings n takes for one variable, the one spelled as it is kept stays, else the first in byte order.
		if slot, held := n.holds(out, key); held {
			if from[slot] == slot || name != key {
				continue
			}
			delete(out, slot)
			delete(from, slot)
		}
		out[key], from[key] = variables[name], name
	}
	return out
}

// holds returns the name env holds the variable name under, in any spelling n takes for the same, and whether it holds it.
func (n names) holds(env map[string]string, name string) (string, bool) {
	if _, ok := env[name]; ok {
		return name, true
	}
	for held := range env {
		if n.same(held, name) {
			return held, true
		}
	}
	return "", false
}

// FreezeClient validates and snapshots client environment variables using local or remote rules plus extra allowed names.
func FreezeClient(variables map[string]string, local bool, extra []string) (*Client, error) {
	if err := CheckClient(variables); err != nil {
		return nil, err
	}
	client := ClientRules(local, extra)
	client.Env = client.Kept(variables)
	return client, nil
}

// Lookup resolves a behavior variable from the frozen client environment if permitted, otherwise from cfg.
func (c *Client) Lookup(cfg *config.Config, name string) (string, bool) {
	if _, host := system.in(hostBehaviour, name); c == nil || host && !c.Local {
		return cfg.LookupEnv(name)
	}
	return c.held(name, system)
}

// held returns the value the frozen client environment holds for the variable name, compared by n, and whether it holds one.
func (c *Client) held(name string, n names) (string, bool) {
	if value, ok := c.Env[name]; ok {
		return value, true
	}
	for held, value := range c.Env {
		if n.same(held, name) {
			return value, true
		}
	}
	return "", false
}

// Tools returns non-secret, non-behavior toolchain variables from a local client, or nil for remote/nil clients.
func (c *Client) Tools() map[string]string {
	return c.tools(system)
}

// tools returns what Tools returns, with variable names compared by n.
func (c *Client) tools(n names) map[string]string {
	if c == nil || !c.Local {
		return nil
	}
	out := map[string]string{}
	for name, value := range c.Env {
		if _, behaviour := n.in(clientBehaviour, name); !behaviour && travels(name, nil, n) {
			out[name] = value
		}
	}
	return out
}

// Toolchain returns a command environment derived from base by stripping client behavior overrides and, for local clients,
// replacing matched toolchain variables (preserving base PATH if the client omitted PATH). A variable the client sends replaces the
// base's in every spelling the server's system takes for the same name, so the environment holds one of each.
func (c *Client) Toolchain(base map[string]string) map[string]string {
	return c.toolchain(base, system)
}

// toolchain returns what Toolchain returns, with variable names compared by n.
func (c *Client) toolchain(base map[string]string, n names) map[string]string {
	env := maps.Clone(base)
	if env == nil {
		env = map[string]string{}
	}
	if c == nil {
		return env
	}
	for _, name := range clientBehaviour {
		if _, host := n.in(hostBehaviour, name); c.Local || !host {
			n.drop(env, name)
		}
	}
	if !c.Local {
		return env
	}
	for name := range env {
		_, listed := n.in(c.Names, name)
		if !n.same(name, "PATH") && (listed && travels(name, c.Secret, n) || n.prefixed(name, c.Prefixes)) {
			delete(env, name)
		}
	}
	for name, value := range c.tools(n) {
		n.drop(env, name)
		env[name] = value
	}
	return env
}
