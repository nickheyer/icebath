package tools

import (
	"errors"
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
	// clientBehaviour lists the client shell variables that change how the session itself behaves, such as its system prompt
	clientBehaviour = []string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT", "ICEBATH_PREFILL_MESSAGES_FILE", "ICEBATH_INFERENCE_PROVIDER", "ICEBATH_ENABLE_PROJECT_PLUGINS"}
	// hostBehaviour lists the behaviour variables that refer to the client's machine, such as a file path. A session keeps them only from a
	// client on this machine
	hostBehaviour = []string{"ICEBATH_PREFILL_MESSAGES_FILE", "ICEBATH_ENABLE_PROJECT_PLUGINS"}
	// toolchainNames and toolchainPrefixes match the toolchain variables in a shell by exact name and by name prefix
	toolchainNames    = []string{"PATH", "VIRTUAL_ENV", "GOPATH", "GOROOT", "CARGO_HOME", "RUSTUP_HOME", "JAVA_HOME"}
	toolchainPrefixes = []string{"CONDA_", "NODE_", "NVM_", "PYENV_"}
	// credentialFragments lists the name fragments that mark a variable as a credential. PASS is left out on purpose because it matches
	// BYPASS_CACHE, COMPASS_DIR and PASSENGER_HOST, and PASSWORD and PASSWD already cover passwords
	credentialFragments = []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "PASSWD", "AUTH", "DSN", "WEBHOOK", "CREDS", "BEARER", "APIKEY",
		"COOKIE"}
)

// clientMaxNames and clientMaxChars cap the variables a session takes from a client: the variable count, and the characters in every
// name and value together
const (
	clientMaxNames = 256
	clientMaxChars = 256 * 1024
)

// ErrClient reports a client environment with more variables or characters than a session takes
var ErrClient = errors.New("Your shell has more variables than a session keeps, which is at most " + strs.Count(clientMaxNames, "variable") + " and " +
	strs.Counted(clientMaxChars, "characters") + " in all. None of them were kept.")

// SecretEnvName reports whether a variable name marks a credential: the name in full Unicode uppercase contains KEY, TOKEN, SECRET,
// PASSWORD, CREDENTIAL, PASSWD, AUTH, DSN, WEBHOOK, CREDS, BEARER, APIKEY or COOKIE. The full uppercase can turn one character into
// several, so ß becomes SS and PAßWORD counts as a credential. The execute_code script scrub and the session client variables share
// this rule.
func SecretEnvName(name string) bool {
	return credential(name, credentialFragments)
}

// credential reports whether the name in full Unicode uppercase contains a fragment
func credential(name string, fragments []string) bool {
	upper := fullUpper(name)
	return slices.ContainsFunc(fragments, func(fragment string) bool { return strings.Contains(upper, fragment) })
}

// fullUpper returns s in full Unicode uppercase, the mapping Python's str.upper applies, where a character such as ß becomes several. A
// byte that is not UTF-8 stays unchanged.
func fullUpper(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(s)
		}
	}
	return strings.ToUpper(s)
}

// codePoints counts the characters in s the way Python counts a str: each UTF-8 character, each lone surrogate in its three-byte form,
// and each other byte counts once.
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

// clientRules returns the rules that decide which client variables a session keeps. Every client keeps the behaviour variables,
// except that a remote client drops the behaviour variables that point at its own machine. A client on this machine also keeps its
// toolchain and the extra names, and every client freezes a copy of the credential fragments with the rules.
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

// travels reports whether a variable may travel from a client's shell into commands: the name is not a credential by the fragments and
// does not start with ICEBATH_. The check applies to a listed toolchain name too, so NODE_AUTH_TOKEN never travels. Nil fragments apply
// the current credential fragments, and an empty list treats every name as safe.
func travels(name string, fragments []string) bool {
	if fragments == nil {
		fragments = credentialFragments
	}
	return !credential(name, fragments) && !strings.HasPrefix(name, "ICEBATH_")
}

func prefixed(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// keeps reports whether the rules keep the variable: a behaviour variable always, and a variable that travels by the frozen credential
// fragments when its name or a name prefix matches the rules
func (c *Client) keeps(name string) bool {
	if slices.Contains(c.Behaviour, name) {
		return true
	}
	return travels(name, c.Secret) && (slices.Contains(c.Names, name) || prefixed(name, c.Prefixes))
}

// CheckClient returns ErrClient when the variables are more than a session takes: more than 256 variables, or more than 262144
// characters in every name and value together, with each character counted the way Python counts a str.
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

// Kept returns the variables that the rules keep. A nil Client keeps every variable, which is how a client environment frozen without
// rules is read.
func (c *Client) Kept(variables map[string]string) map[string]string {
	out := make(map[string]string, len(variables))
	for name, value := range variables {
		if c == nil || c.keeps(name) {
			out[name] = value
		}
	}
	return out
}

// ClientVariables returns the variables in this process's shell that a session started from this process keeps from its client: the
// behaviour variables, the toolchain and the extra names that the profile's client variables setting lists.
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

// FreezeClient returns the client that a session freezes from the variables that came with its first message, kept by the rules for a
// client on this machine or for a remote client, with extra listing the profile's client variables. It returns ErrClient for more
// variables than a session takes.
func FreezeClient(variables map[string]string, local bool, extra []string) (*Client, error) {
	if err := CheckClient(variables); err != nil {
		return nil, err
	}
	client := clientRules(local, extra)
	client.Env = client.Kept(variables)
	return client, nil
}

// Lookup returns a behaviour variable's value for the session: the client's value when the session's client is allowed to set the
// variable, otherwise the value from the session profile's environment. It returns false when that source does not set the variable.
func (c *Client) Lookup(cfg *config.Config, name string) (string, bool) {
	if c == nil || slices.Contains(hostBehaviour, name) && !c.Local {
		return cfg.LookupEnv(name)
	}
	value, ok := c.Env[name]
	return value, ok
}

// Tools returns the toolchain variables that a client on this machine sent. The session's commands start with these variables: every
// kept variable except the behaviour variables and the variables that do not travel by the current credential fragments. A remote
// client and a nil Client give a nil map.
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

// Toolchain returns the starting environment for the session's commands: base without the behaviour variables that the client sets.
// For a client on this machine, every toolchain variable in base that the frozen rules cover is replaced by the client's own toolchain,
// and PATH stays in base when the client's variables lack PATH.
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
