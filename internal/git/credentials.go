package git

import (
	"context"
	"encoding/base64"
	"maps"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// githubHosts lists hostnames that accept GitHub tokens.
var githubHosts = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"github.com": true, "www.github.com": true, "gist.github.com": true}
})

// credentialRequired matches git error messages indicating missing or rejected credentials.
var credentialRequired = lazyRegexp(`(?i)could not read (?:username|password)|terminal prompts disabled|authentication failed|` +
	`(?:error|status|http)[: ]+40[13]\b`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// basicAuth stores credentials for HTTP Basic authentication.
type basicAuth struct{ username, password string }

// httpsOrigin extracts the https://host origin from raw, or returns false.
func httpsOrigin(raw string) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return "", false
	}
	return "https://" + parsed.Host, true
}

// ghToken returns the active gh CLI auth token, ignoring exported token env vars.
func ghToken(ctx context.Context, base map[string]string) string {
	env := Env(ctx, base)
	gh := packages.Lookup("gh", env)
	if _, err := exec.LookPath(gh); err != nil {
		return ""
	}
	env["GH_PROMPT_DISABLED"] = "1"
	delete(env, "GH_TOKEN")
	delete(env, "GITHUB_TOKEN")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, "auth", "token")
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// fill queries configured git credential helpers non-interactively for origin.
func fill(ctx context.Context, base map[string]string, origin string) (basicAuth, bool) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return basicAuth{}, false
	}
	env := maps.Clone(environ(base))
	env["GIT_TERMINAL_PROMPT"], env["GCM_INTERACTIVE"] = "0", "Never"
	delete(env, "GIT_ASKPASS")
	delete(env, "SSH_ASKPASS")
	result, err := Run(ctx, "", env, 15*time.Second, []byte("protocol=https\nhost="+parsed.Host+"\n\n"), "-c", "core.askPass=", "credential", "fill")
	if err != nil || result.Code != 0 {
		return basicAuth{}, false
	}
	fields := map[string]string{}
	for _, line := range Lines(result.Stdout) {
		if key, value, ok := strings.Cut(line, "="); ok {
			fields[key] = value
		}
	}
	if fields["password"] == "" {
		return basicAuth{}, false
	}
	return basicAuth{fields["username"], fields["password"]}, true
}

// Fetch runs a network git command anonymously first, retrying with env tokens, gh auth, or git credential helpers on auth failure.
func Fetch(ctx context.Context, dir string, timeout time.Duration, address string, base map[string]string, lookup func(name string) string,
	args ...string) (*Result, error) {
	env := Env(ctx, base)
	delete(env, "GIT_ASKPASS")
	delete(env, "SSH_ASKPASS")
	result, err := Run(ctx, dir, env, timeout, nil, args...)
	if err != nil || result.Code == 0 || !credentialRequired().MatchString(result.Stderr+"\n"+result.Stdout) {
		return result, err
	}
	origin, ok := httpsOrigin(address)
	if !ok {
		return result, nil
	}
	// envToken identifies credentials sourced from GITHUB_TOKEN or GH_TOKEN.
	const envToken = "env"
	type candidate struct {
		source string
		find   func() (basicAuth, bool)
	}
	var candidates []candidate
	if parsed, _ := url.Parse(origin); githubHosts()[parsed.Hostname()] {
		token := func(value string) (basicAuth, bool) { return basicAuth{"x-access-token", value}, value != "" }
		candidates = append(candidates,
			candidate{envToken, func() (basicAuth, bool) {
				for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
					if value := strings.TrimSpace(lookup(name)); value != "" {
						return token(value)
					}
				}
				return basicAuth{}, false
			}},
			candidate{"gh", func() (basicAuth, bool) { return token(ghToken(ctx, base)) }})
	}
	candidates = append(candidates, candidate{"helper", func() (basicAuth, bool) { return fill(ctx, base, origin) }})
	tried := map[basicAuth]bool{}
	refusedEnv := false
	required := credentialRequired()
	for _, c := range candidates {
		auth, ok := c.find()
		if !ok || tried[auth] {
			continue
		}
		tried[auth] = true
		authed := maps.Clone(env)
		Configure(authed, [2]string{"http." + origin + "/.extraheader",
			"Authorization: basic " + base64.StdEncoding.EncodeToString([]byte(auth.username+":"+auth.password))})
		if result, err = Run(ctx, dir, authed, timeout, nil, args...); err != nil || result.Code == 0 ||
			!required.MatchString(result.Stderr+"\n"+result.Stdout) {
			return result, err
		}
		refusedEnv = refusedEnv || c.source == envToken
	}
	if refusedEnv {
		result.Stderr += "\nhint: GitHub rejected the profile's GITHUB_TOKEN or GH_TOKEN. Replace or unset it to fall back to gh CLI auth."
	}
	return result, nil
}
