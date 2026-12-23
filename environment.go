package icebath

import (
	"context"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
)

// Environment is what a session learns about the program that creates it, which the first message of the session carries: the
// variables of this process's environment the session keeps, this computer's name, and whether icebath started this process. The
// server decides which variables a session keeps (ToolService.ClientEnvRules) and Client.Environment applies its rules here, where the
// environment is, so no secret leaves this process.
type Environment struct {
	// Env holds the variables the session keeps: the ones that change how a session behaves, and, for a client on the server's
	// computer, the toolchain variables and the names the profile's terminal.client_env_passthrough setting adds. Never a secret
	Env map[string]string
	// Host is this computer's name, by which the server tells whether the toolchain in Env is its own
	Host string
	// Launched says icebath started this process: a command an agent ran, a delegated session or a background job, where nobody
	// answers the session's prompts
	Launched bool
	// Local says the server takes this client to be on its own computer, so the session's commands run with the toolchain in Env
	Local bool
	// Over says the variables the rules keep were more than a session takes, so Env is empty: the server would have refused all of them
	Over bool
}

// Environment returns the environment a session that the window creates in profile, the window's profile when empty, learns about
// this program. It asks the server for the rules a session keeps a client's environment by and applies them to this process's
// environment:
//   - A variable whose name the rules list as a behaviour variable is kept.
//   - Any other variable is dropped when its name, upper-cased by full Unicode rules, holds one of the secret fragments, or starts with
//     ICEBATH_, and is kept when its name is one of the rules' names or starts with one of their prefixes.
//   - When what is kept is more than the most variables, or the most code points across names and values, a session takes, nothing is
//     kept and Over is set.
//   - Launched is set when any variable the rules list as launched is present, whatever its value.
//
// Names are compared without regard to letter case when either system takes names that differ only in case for one variable, as
// Windows does: this computer's, where the names live, or the server's, where the session's commands see them (the rules' any_case). A
// variable is then sent as the rules spell it, the whole name a list names and the prefix of a name a prefix names, so the server keeps
// it whichever way it compares names, and of two spellings of one variable only one is sent: the one already spelled as it is sent,
// else the first in byte order. The session freezes the environment with its first message and applies the same rules again. Fill a
// request with Send, Create or Run.
func (c *Client) Environment(ctx context.Context, profile string) (*Environment, error) {
	host, _ := os.Hostname()
	rules, err := toolsv1connect.NewToolServiceClient(c.conn).ClientEnvRules(ctx, &toolsv1.ClientEnvRulesRequest{Profile: profile,
		ClientHost: host})
	if err != nil {
		return nil, err
	}
	all := processEnv()
	fold := foldsNames(clientFolds, rules)
	e := &Environment{Env: keptEnv(rules, all, fold), Host: host, Local: rules.GetLocal()}
	if !withinLimits(e.Env, int(rules.GetMaxNames()), int(rules.GetMaxChars())) {
		e.Env, e.Over = map[string]string{}, true
	}
	for name := range all {
		if slices.ContainsFunc(rules.GetLaunched(), func(marker string) bool { return sameName(name, marker, fold) }) {
			e.Launched = true
			break
		}
	}
	return e, nil
}

// clientFolds says this computer's system takes variable names that differ only in letter case for one variable, as Windows does.
const clientFolds = runtime.GOOS == "windows"

// foldsNames reports whether a client whose system folds names as client says compares variable names without regard to letter case
// under rules: when either its own system or the server's folds them.
func foldsNames(client bool, rules *toolsv1.ClientEnvRulesResponse) bool {
	return client || rules.GetAnyCase()
}

// keptEnv returns the variables of all the rules keep, each under the name keptAs gives it, with names compared without regard to
// letter case when fold is set. Of two variables kept under names fold takes for one, the one whose own name is the name it is kept
// under is kept, else the first in byte order, so each variable is sent once.
func keptEnv(rules *toolsv1.ClientEnvRulesResponse, all map[string]string, fold bool) map[string]string {
	out := map[string]string{}
	from := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		sent, ok := keptAs(rules, name, fold)
		if !ok {
			continue
		}
		if slot, taken := heldName(out, sent, fold); taken {
			if from[slot] == slot || name != sent {
				continue
			}
			delete(out, slot)
			delete(from, slot)
		}
		out[sent], from[sent] = all[name], name
	}
	return out
}

// heldName returns the name env holds the variable name under, compared as fold says, and whether it holds it.
func heldName(env map[string]string, name string, fold bool) (string, bool) {
	if _, ok := env[name]; ok {
		return name, true
	}
	for held := range env {
		if sameName(held, name, fold) {
			return held, true
		}
	}
	return "", false
}

// Send fills request, the first message of a session, with the environment: client_env, client_host and launched.
func (e *Environment) Send(request *agentv1.SendRequest) {
	request.ClientEnv, request.ClientHost, request.Launched = cloneEnv(e.Env), e.Host, e.Launched
}

// Create fills request, which creates a session, with the environment: client_env and client_host. Launched travels with the session's
// first message (Send), which tells the server nobody answers its prompts.
func (e *Environment) Create(request *sessionsv1.CreateRequest) {
	request.ClientEnv, request.ClientHost = &sessionsv1.ClientEnv{Values: cloneEnv(e.Env)}, e.Host
}

// Run fills request, a run of AgentService.Run, with the environment: client_env, client_host and launched.
func (e *Environment) Run(request *agentv1.RunRequest) {
	request.ClientEnv, request.ClientHost, request.Launched = cloneEnv(e.Env), e.Host, e.Launched
}

// cloneEnv returns a copy of env that a request owns, never nil.
func cloneEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for name, value := range env {
		out[name] = value
	}
	return out
}

// processEnv returns this process's environment by name. A name that appears twice keeps its first value, as a lookup finds it, and an
// entry with no name, such as the drive entries Windows keeps, is left out.
func processEnv() map[string]string {
	all := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" {
			if _, seen := all[name]; !seen {
				all[name] = value
			}
		}
	}
	return all
}

// keptAs reports whether the rules keep the variable name, with names compared without regard to letter case when fold is set, and the
// name it is sent under: as the rules spell it when a list names it, with the rules' spelling of the prefix when a prefix names it.
func keptAs(rules *toolsv1.ClientEnvRulesResponse, name string, fold bool) (string, bool) {
	if listed, ok := listedName(rules.GetBehaviour(), name, fold); ok {
		return listed, true
	}
	upper := upperName(name)
	if slices.ContainsFunc(rules.GetSecret(), func(fragment string) bool { return fragment != "" && strings.Contains(upper, fragment) }) ||
		hasPrefixName(name, "ICEBATH_", fold) {
		return "", false
	}
	if listed, ok := listedName(rules.GetNames(), name, fold); ok {
		return listed, true
	}
	for _, prefix := range rules.GetPrefixes() {
		if prefix != "" && hasPrefixName(name, prefix, fold) {
			return prefix + name[len(prefix):], true
		}
	}
	return "", false
}

// listedName returns the entry of names that is name, the one spelled as name first, compared as fold says.
func listedName(names []string, name string, fold bool) (string, bool) {
	if slices.Contains(names, name) {
		return name, true
	}
	for _, listed := range names {
		if sameName(listed, name, fold) {
			return listed, true
		}
	}
	return "", false
}

// sameName reports whether a and b name one variable: exactly, and without regard to letter case when fold is set.
func sameName(a, b string, fold bool) bool {
	return a == b || fold && strings.EqualFold(a, b)
}

// hasPrefixName reports whether the variable name starts with prefix, compared as fold says.
func hasPrefixName(name, prefix string, fold bool) bool {
	return len(name) >= len(prefix) && sameName(name[:len(prefix)], prefix, fold)
}

// upperName returns name upper-cased by full Unicode rules, which turn ß into SS, leaving bytes that are no valid UTF-8 as they are.
func upperName(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(name)
		}
	}
	return strings.ToUpper(name)
}

// withinLimits reports whether env holds at most names variables and at most chars code points across its names and values.
func withinLimits(env map[string]string, names, chars int) bool {
	if len(env) > names {
		return false
	}
	total := 0
	for name, value := range env {
		total += codePoints(name) + codePoints(value)
	}
	return total <= chars
}

// codePoints counts the code points of s as the server counts them: each valid rune once, each byte that is no valid UTF-8 once, and a
// lone UTF-16 surrogate written in three bytes, as an environment read on Windows may hold, once.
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
