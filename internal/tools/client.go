package tools

import (
	"maps"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// clientMaxNames and clientMaxChars cap the variable count and total character budget imported from a client environment.
const (
	clientMaxNames = 256
	clientMaxChars = 256 * 1024
)

// ErrClient reports that a client environment exceeded the session variable or character limit.
var ErrClient error = clientLimit{}

// clientLimit is the type of ErrClient. Its message names both limits.
type clientLimit struct{}

func (clientLimit) Error() string {
	return "Shell environment exceeds the session limit of " + strs.Count(clientMaxNames, "variable") + " and " +
		strs.Counted(clientMaxChars, "characters") + " total; all variables were ignored."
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

// clientRules builds the filtering policy for a client environment. Remote clients retain only non-host behavior variables;
// local clients also retain toolchain variables and extra allowed names, freezing a snapshot of credentialFragments.
func clientRules(local bool, extra []string) *Client {
	rules := &Client{Local: local, Behaviour: []string{}, Names: []string{}, Prefixes: []string{}, Secret: slices.Clone(credentialFragments)}
	for _, name := range clientBehaviour {
		if local || !slices.Contains(hostBehaviour, name) {
			rules.Behaviour = append(rules.Behaviour, name)
		}
	}
	if !local {
		return rules
	}
	for _, name := range append(slices.Clone(toolchainNames), extra...) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(rules.Names, name) {
			rules.Names = append(rules.Names, name)
		}
	}
	slices.Sort(rules.Names)
	rules.Prefixes = slices.Clone(toolchainPrefixes)
	return rules
}

// travels reports whether a variable may pass into command environments (not a secret and not ICEBATH_*).
func travels(name string, fragments []string) bool {
	if fragments == nil {
		fragments = credentialFragments
	}
	return !credential(name, fragments) && !strings.HasPrefix(name, "ICEBATH_")
}

func prefixed(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// keeps reports whether c retains variable name (behavior variables always; toolchain/extra names if non-secret).
func (c *Client) keeps(name string) bool {
	if slices.Contains(c.Behaviour, name) {
		return true
	}
	return travels(name, c.Secret) && (slices.Contains(c.Names, name) || prefixed(name, c.Prefixes))
}

// CheckClient returns ErrClient if variables exceeds 256 entries or 262,144 total code points across keys and values.
func CheckClient(variables map[string]string) error {
	if len(variables) > clientMaxNames {
		return ErrClient
	}
	total := 0
	for name, value := range variables {
		total += codePoints(name) + codePoints(value)
	}
	if total > clientMaxChars {
		return ErrClient
	}
	return nil
}

// Kept returns the subset of variables allowed by c, or all entries if c is nil.
func (c *Client) Kept(variables map[string]string) map[string]string {
	out := make(map[string]string, len(variables))
	for name, value := range variables {
		if c == nil || c.keeps(name) {
			out[name] = value
		}
	}
	return out
}

// ClientVariables collects allowed behavior, toolchain, and extra variables from the current process environment.
func ClientVariables(extra []string) map[string]string {
	rules := clientRules(true, extra)
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" && rules.keeps(name) {
			if _, seen := out[name]; !seen {
				out[name] = value
			}
		}
	}
	return out
}

// FreezeClient validates and snapshots client environment variables using local or remote rules plus extra allowed names.
func FreezeClient(variables map[string]string, local bool, extra []string) (*Client, error) {
	if err := CheckClient(variables); err != nil {
		return nil, err
	}
	client := clientRules(local, extra)
	client.Env = client.Kept(variables)
	return client, nil
}

// Lookup resolves a behavior variable from the frozen client environment if permitted, otherwise from cfg.
func (c *Client) Lookup(cfg *config.Config, name string) (string, bool) {
	if c == nil || slices.Contains(hostBehaviour, name) && !c.Local {
		return cfg.LookupEnv(name)
	}
	value, ok := c.Env[name]
	return value, ok
}

// Tools returns non-secret, non-behavior toolchain variables from a local client, or nil for remote/nil clients.
func (c *Client) Tools() map[string]string {
	if c == nil || !c.Local {
		return nil
	}
	out := map[string]string{}
	for name, value := range c.Env {
		if !slices.Contains(clientBehaviour, name) && travels(name, nil) {
			out[name] = value
		}
	}
	return out
}

// Toolchain returns a command environment derived from base by stripping client behavior overrides and, for local clients,
// replacing matched toolchain variables (preserving base PATH if the client omitted PATH).
func (c *Client) Toolchain(base map[string]string) map[string]string {
	env := maps.Clone(base)
	if env == nil {
		env = map[string]string{}
	}
	if c == nil {
		return env
	}
	for _, name := range clientBehaviour {
		if c.Local || !slices.Contains(hostBehaviour, name) {
			delete(env, name)
		}
	}
	if !c.Local {
		return env
	}
	for name := range env {
		if name != "PATH" && (slices.Contains(c.Names, name) && travels(name, c.Secret) || prefixed(name, c.Prefixes)) {
			delete(env, name)
		}
	}
	maps.Copy(env, c.Tools())
	return env
}
