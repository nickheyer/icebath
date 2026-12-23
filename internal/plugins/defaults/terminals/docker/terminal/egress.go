package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Container path for the egress proxy CA certificate.
	containerCA = "/etc/ssl/certs/icebath-egress-ca.crt"
	// Temporary key storing the NODE_OPTIONS flag required by the egress proxy.
	nodeOptionsAppend = "_ICEBATH_EGRESS_NODE_OPTIONS_APPEND"
)

// Environment variables controlled by the egress proxy.
var proxyControl = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "REQUESTS_CA_BUNDLE", "SSL_CERT_FILE",
	"CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// Mutually exclusive NODE_OPTIONS CA store flags.
var caModes = []string{"--use-openssl-ca", "--use-bundled-ca"}

// egressTarget describes where a Docker container reaches the key proxy: the proxy host, the proxy-only network the container joins when
// it reaches the proxy there, and the --add-host flags that define the host otherwise. The zero target is host.docker.internal mapped to
// the host gateway.
type egressTarget struct {
	network string
	host    string
	hosts   []string
}

// egress stores container mounts, host entries, network selection, and environment overrides for the egress proxy.
type egress struct {
	// CA mount, proxy environment overrides, host gateway flags, and optional proxy-only network name.
	volumes   []string
	overrides map[string]string
	hosts     []string
	network   string
	// Provider environment variable names replaced by proxy tokens.
	keys []string
	// Fail container startup and disallow conflicting settings if the proxy is unavailable.
	enforce bool
}

// proxyReady validates whether an enabled proxy is ready for container use. It returns false without error when the proxy
// is disabled or degraded with Required off.
func proxyReady(proxy terminal.Proxy) (bool, error) {
	if !proxy.Enabled {
		return false, nil
	}
	degraded := func(text string) (bool, error) {
		if proxy.Enforce {
			return false, errors.New(text)
		}
		log.Warn().Msg(text + " The sandbox starts without the proxy (enforce_on_docker=false).")
		return false, nil
	}
	switch {
	case !proxy.Configured:
		return degraded("The key proxy is enabled but not configured. Run /egress setup.")
	case !proxy.Running:
		return degraded(fmt.Sprintf("The key proxy is enabled but not running on port %d. Run /egress start.", proxy.Port))
	case proxy.CA == "" || !fsx.IsFile(proxy.CA):
		return degraded(fmt.Sprintf("The key proxy CA certificate is missing at %s. Run /egress setup.", proxy.CA))
	case len(proxy.Tokens) == 0:
		return degraded("The key proxy is configured, but mappings.json is empty or invalid. Run /egress setup before starting a sandbox.")
	}
	return true, nil
}

// egressOf builds container proxy settings from the terminal proxy state and the target where the container reaches the proxy.
func egressOf(proxy terminal.Proxy, target egressTarget) (egress, error) {
	if !proxy.Enabled {
		return egress{enforce: true}, nil
	}
	ready, err := proxyReady(proxy)
	if err != nil || !ready {
		return egress{}, err
	}
	host := "host.docker.internal"
	hosts := []string{"--add-host", "host.docker.internal:host-gateway"}
	network := ""
	switch {
	case target.network != "" && target.host != "":
		host, hosts, network = target.host, nil, target.network
	case target.host != "":
		host, hosts = target.host, target.hosts
	}
	secure, plain := fmt.Sprintf("http://%s:%d", host, proxy.Port), fmt.Sprintf("http://%s:%d", host, proxy.Port+1)
	overrides := map[string]string{
		"HTTPS_PROXY": secure, "https_proxy": secure, "HTTP_PROXY": plain, "http_proxy": plain,
		"NO_PROXY": "127.0.0.1,localhost,::1", "no_proxy": "127.0.0.1,localhost,::1",
		"REQUESTS_CA_BUNDLE": containerCA, "SSL_CERT_FILE": containerCA, "CURL_CA_BUNDLE": containerCA, "NODE_EXTRA_CA_CERTS": containerCA,
		"ICEBATH_EGRESS_PROXY": "1", nodeOptionsAppend: "--use-openssl-ca",
	}
	var keys []string
	for _, token := range proxy.Tokens {
		overrides[token.Name] = token.Token
		overrides["ICEBATH_PROXY_TOKEN_"+token.Name] = token.Token
		for _, alias := range token.Aliases {
			overrides[alias] = token.Token
		}
		keys = append(keys, token.Name)
	}
	return egress{volumes: []string{"-v", proxy.CA + ":" + containerCA + ":ro"}, overrides: overrides, hosts: hosts, network: network,
		keys: keys, enforce: proxy.Enforce}, nil
}

// label returns a fingerprint of the egress proxy configuration for container matching.
func (e egress) label() string {
	if len(e.volumes) == 0 && len(e.overrides) == 0 && len(e.hosts) == 0 && e.network == "" {
		return "off"
	}
	fields := map[string]any{"env_overrides": e.overrides, "host_args": e.hosts, "volume_args": e.volumes}
	if e.network != "" {
		fields["network"] = e.network
	}
	payload, _ := json.Marshal(fields)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])[:24]
}

// critical returns uppercased environment variable names controlled by the egress proxy.
func (e egress) critical() map[string]bool {
	out := map[string]bool{"NODE_OPTIONS": true}
	for _, name := range proxyControl {
		out[strings.ToUpper(name)] = true
	}
	for name := range e.overrides {
		out[strings.ToUpper(name)] = true
	}
	return out
}

// collision returns an error when proxy enforcement is enabled, or logs a warning otherwise.
func collision(text string, enforce bool, remedy, consequence string) error {
	if enforce {
		return errors.New(text + " " + remedy)
	}
	log.Warn().Bool("enforce_on_docker", false).Msg(text + " proxy.enforce_on_docker is off. " + consequence)
	return nil
}

// checkForward rejects forwarded variables that expose real secret values when the proxy is active.
func (e egress) checkForward(forward []string, words terminal.Said) error {
	critical := e.critical()
	var hit []string
	for _, name := range forward {
		if critical[strings.ToUpper(name)] {
			hit = append(hit, name)
		}
	}
	if len(hit) == 0 {
		return nil
	}
	slices.Sort(hit)
	return collision(fmt.Sprintf("Forwarded in the Docker settings of /sandbox would expose real values for %s, bypassing the key proxy.",
		listOf(words.All(hit))), e.enforce,
		"Remove them from Forwarded, or turn off proxy.enforce_on_docker in /settings.",
		"Forwarded values override proxy tokens.")
}

// checkEnv rejects configured environment variables that override proxy settings.
func (e egress) checkEnv(env map[string]string) error {
	keys := map[string]bool{}
	for _, name := range e.keys {
		keys[name] = true
	}
	collides := func(name string) bool {
		value, set := env[name]
		if !set {
			return false
		}
		override, proxied := e.overrides[name]
		if keys[name] {
			return !proxied || value != override
		}
		return proxied && value != override
	}
	var hit []string
	for _, name := range proxyControl {
		if collides(name) {
			hit = append(hit, name)
		}
	}
	for name := range keys {
		if !slices.Contains(proxyControl, name) && collides(name) {
			hit = append(hit, name)
		}
	}
	if len(hit) == 0 {
		return nil
	}
	slices.Sort(hit)
	return collision(fmt.Sprintf("Variables in the Docker settings of /sandbox set %s, which the key proxy manages.", listOf(hit)), e.enforce,
		"Remove them from Variables, or turn off proxy.enforce_on_docker in /settings to use your values.",
		"Configured values override the proxy and bypass it.")
}

// Single-letter docker run flags that take no argument, before -e in a flag cluster.
const boolShorthands = "ditPq"

// envFlag parses --env, --env-file, or -e flags and returns any inline value.
func envFlag(arg string) (kind string, inline *string, ok bool) {
	if strings.HasPrefix(arg, "--") {
		flag, value, hasValue := strings.Cut(arg, "=")
		if flag != "--env" && flag != "--env-file" {
			return "", nil, false
		}
		if hasValue {
			return flag[2:], &value, true
		}
		return flag[2:], nil, true
	}
	if !strings.HasPrefix(arg, "-") {
		return "", nil, false
	}
	for i, ch := range arg[1:] {
		if strings.ContainsRune(boolShorthands, ch) {
			continue
		}
		if ch != 'e' {
			return "", nil, false
		}
		rest := strings.TrimPrefix(arg[i+2:], "=")
		if rest == "" {
			return "env", nil, true
		}
		return "env", &rest, true
	}
	return "", nil, false
}

// checkExtra rejects ExtraArgs flags that override proxy-controlled variables or network modes.
func (e egress) checkExtra(extra []string, words terminal.Said) error {
	critical := e.critical()
	seen := map[string]bool{}
	for i := 0; i < len(extra); {
		arg := extra[i]
		if arg == "--" {
			break
		}
		if kind, inline, ok := envFlag(arg); ok {
			if kind == "env-file" {
				seen["--env-file"] = true
			} else {
				value := ""
				if inline != nil {
					value = *inline
				} else if i+1 < len(extra) {
					value = extra[i+1]
				}
				if name, _, _ := strings.Cut(value, "="); critical[strings.ToUpper(name)] {
					seen[name] = true
				}
			}
			if inline != nil {
				i++
			} else {
				i += 2
			}
			continue
		}
		if flag, _, _ := strings.Cut(arg, "="); flag == "--network" || flag == "--net" {
			seen[arg] = true
		}
		i++
	}
	if len(seen) == 0 {
		return nil
	}
	hit := make([]string, 0, len(seen))
	for name := range seen {
		hit = append(hit, name)
	}
	slices.Sort(hit)
	return collision(fmt.Sprintf("Flags in the Docker settings of /sandbox set %s, which the key proxy controls.", listOf(words.All(hit))),
		e.enforce,
		"Remove those flags, or turn off proxy.enforce_on_docker in /settings.",
		"Extra flags may bypass the proxy.")
}

// merge combines configured variables with proxy overrides and ensures NODE_OPTIONS includes the required CA flag.
func (e egress) merge(env map[string]string) map[string]string {
	merged := map[string]string{}
	first, second := e.overrides, env
	if e.enforce && len(e.overrides) > 0 {
		first, second = env, e.overrides
	}
	for name, value := range first {
		merged[name] = value
	}
	for name, value := range second {
		merged[name] = value
	}
	required, ok := merged[nodeOptionsAppend]
	delete(merged, nodeOptionsAppend)
	if required = strings.TrimSpace(required); !ok || required == "" {
		return merged
	}
	tokens := strings.Fields(merged["NODE_OPTIONS"])
	if slices.Contains(caModes, required) {
		var dropped, kept []string
		for _, token := range tokens {
			if slices.Contains(caModes, token) && token != required {
				dropped = append(dropped, token)
				continue
			}
			kept = append(kept, token)
		}
		if len(dropped) > 0 {
			log.Warn().Str("dropped", listOf(dropped)).Str("required", required).
				Msg("Overriding " + strs.Count(len(dropped), "conflicting NODE_OPTIONS CA-mode flag") +
					" with the egress-required flag to keep Node routed through the egress CA store.")
		}
		tokens = kept
	}
	if !slices.Contains(tokens, required) {
		tokens = append(tokens, required)
	}
	if joined := strings.Join(tokens, " "); joined != "" {
		merged["NODE_OPTIONS"] = joined
	} else {
		delete(merged, "NODE_OPTIONS")
	}
	return merged
}

// listOf formats items as a quoted, comma-separated list with "and".
func listOf(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = strconv.Quote(item)
	}
	return strs.And(quoted)
}
