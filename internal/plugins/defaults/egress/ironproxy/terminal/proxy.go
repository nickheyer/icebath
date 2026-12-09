package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/packages"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// runTimeout limits each quick program run, such as iron-proxy --version
	runTimeout = 30 * time.Second
	// startupGrace is the time limit for a started daemon to start listening
	startupGrace = 5 * time.Second
	// ManagementKeyEnv is the variable that gives the daemon its management API key
	ManagementKeyEnv = "ICEBATH_IRON_PROXY_MGMT_KEY"
	// managementOffset places the management API port this many ports above the tunnel port
	managementOffset = 2
	// reloadTimeout limits one reload request to the management API
	reloadTimeout = 15 * time.Second
	// NonceEnv is the variable stamped on each daemon that this process starts. The stamp sets that daemon apart from another process
	// that later takes the same pid
	NonceEnv = "ICEBATH_IRON_PROXY_NONCE"
	// nonceRead is the byte limit for reading a stamp file
	nonceRead = 256
)

// DefaultHosts lists the hosts that sandboxes may reach for inference. A host list in the settings replaces it
var DefaultHosts = []string{"openrouter.ai", "*.openrouter.ai", "api.openai.com", "api.anthropic.com", "generativelanguage.googleapis.com",
	"api.x.ai", "api.mistral.ai", "api.groq.com", "api.together.xyz", "api.deepseek.com"}

// provider is a provider key that the proxy swaps. env is the variable with the key, hosts lists the hosts where the swap happens,
// headers lists the request headers with the key, and aliases lists other variables with the same key
type provider struct {
	env     string
	hosts   []string
	headers []string
	aliases []string
}

// bearers lists the providers that send their key as a bearer token
var bearers = []provider{
	{env: "OPENROUTER_API_KEY", hosts: []string{"openrouter.ai", "*.openrouter.ai"}}, {env: "OPENAI_API_KEY", hosts: []string{"api.openai.com"}},
	{env: "GROQ_API_KEY", hosts: []string{"api.groq.com"}}, {env: "TOGETHER_API_KEY", hosts: []string{"api.together.xyz"}},
	{env: "DEEPSEEK_API_KEY", hosts: []string{"api.deepseek.com"}}, {env: "MISTRAL_API_KEY", hosts: []string{"api.mistral.ai"}},
	{env: "XAI_API_KEY", hosts: []string{"api.x.ai"}},
}

// headered lists the providers that send their key in another header
var headered = []provider{
	{env: "ANTHROPIC_API_KEY", hosts: []string{"api.anthropic.com"}, headers: []string{"x-api-key", "Authorization"}},
	{env: "AZURE_OPENAI_API_KEY", hosts: []string{"*.openai.azure.com", "*.cognitiveservices.azure.com", "*.services.ai.azure.com"},
		headers: []string{"api-key", "Authorization"}},
	{env: "GEMINI_API_KEY", hosts: []string{"generativelanguage.googleapis.com"}, headers: []string{"x-goog-api-key"}, aliases: []string{"GOOGLE_API_KEY"}},
}

// Uncoverable lists credentials that a header swap can't replace: signed requests and service account files
var Uncoverable = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "GOOGLE_APPLICATION_CREDENTIALS"}

// DefaultDenyCIDRs lists the address ranges that the proxy blocks by default, even when an allowed host resolves to an address in them.
var DefaultDenyCIDRs = ironconfig.DefaultDeny

// recursion lists the variables that would send the daemon traffic through another proxy. daemonEnv removes them from the daemon
// environment
var recursion = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// BearerNames returns the variable names for the bearer providers in sorted order
func BearerNames() []string {
	names := make([]string, len(bearers))
	for i, p := range bearers {
		names[i] = p.env
	}
	slices.Sort(names)
	return names
}

// Status reports the proxy state for a profile
type Status struct {
	Binary, Version string
	// Config and Authority are the paths to proxy.yaml and the certificate. Each is empty until icebath generates the file
	Config, Authority string
	PID               int
	Listening         bool
	Port              int
}

// Configured reports whether proxy.yaml and the certificate are on disk
func (s Status) Configured() bool {
	return s.Config != "" && fsx.IsFile(s.Config) && s.Authority != "" && fsx.IsFile(s.Authority)
}

// Mapping is one provider key that the proxy swaps for a proxy token
type Mapping struct {
	Token   string   `json:"proxy_token"`
	Env     string   `json:"env_name"`
	Hosts   []string `json:"upstream_hosts"`
	Headers []string `json:"match_headers"`
	Aliases []string `json:"alias_env_names"`
}

// Egress runs the iron-proxy egress firewall for each profile. It finds the program, makes the certificate authority, mints the tokens
// that the proxy swaps for the real keys, writes proxy.yaml and starts the daemon. Its files live in the profile proxy folder, and it
// keeps the stamps for the daemons that this process started
type Egress struct {
	// terminal is the terminal host. Docker finds the container program with the child environment that it builds for the profile
	terminal *terminal.Terminal
	packages *packages.Registry
	secrets  *secrets.Registry
	mu       sync.Mutex
	nonces   map[string]string
	// versions keeps the version text that each program printed, by program path. listens keeps the text that each proxy.yaml section
	// sets, and mapped keeps the tokens in each mappings.json, both by file path. Each entry also keeps the file version from just
	// before the read. An entry stays only while its file is settled, and a changed file is read again
	versions map[string]stamped[string]
	listens  map[string]stamped[map[string]map[string]string]
	mapped   map[string]stamped[[]Mapping]
}

// stamped is a value read from a file, with the file version from just before the read (fsx.Settled)
type stamped[T any] struct {
	version string
	held    T
}

// of reports whether the kept value matches the file now: the version is the same and the file is settled. A file that changed a moment
// ago may change again without a new version
func (k stamped[T]) of(version string, settled bool) bool {
	return settled && version != "" && k.version == version
}

func newEgress(host *terminal.Terminal, pk *packages.Registry, sources *secrets.Registry) *Egress {
	return &Egress{terminal: host, packages: pk, secrets: sources, nonces: map[string]string{}, versions: map[string]stamped[string]{},
		listens: map[string]stamped[map[string]map[string]string]{}, mapped: map[string]stamped[[]Mapping]{}}
}

// dir returns the profile proxy folder, and makes it with mode 0700 when make is true
func (e *Egress) dir(cfg *config.Config, make bool) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "proxy")
	if !make {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

// Dir returns the profile proxy folder
func (e *Egress) Dir(cfg *config.Config) string {
	dir, _ := e.dir(cfg, false)
	return dir
}

// LogFile is the file name in the proxy folder for the proxy log
const LogFile = "iron-proxy.log"

// AuditFile is the file name in the proxy folder for the request audit log
const AuditFile = "audit.log"

// Find returns the iron-proxy program from the search path, then from the package store. When install is true and the profile allows it,
// Find installs the program
func (e *Egress) Find(ctx context.Context, cfg *config.Config, install bool) string {
	return e.packages.Host().Program(ctx, cfg, ironpackages.IronProxy, "iron-proxy", install)
}

// Install installs the pinned program at the user's request, hashes and repairs its store entry again, and returns the program path
func (e *Egress) Install(ctx context.Context, cfg *config.Config) (string, error) {
	binary, err := e.packages.Host().Provide(ctx, cfg, ironpackages.IronProxy)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	delete(e.versions, binary)
	e.mu.Unlock()
	return binary, nil
}

// Version returns the version text that the program prints. The text stays cached by program path while the file is unchanged. Version
// returns an empty string when the program prints nothing
func (e *Egress) Version(ctx context.Context, binary string) string {
	version, settled := fsx.Settled(binary)
	e.mu.Lock()
	known, ok := e.versions[binary]
	e.mu.Unlock()
	if ok && known.of(version, settled) {
		return known.held
	}
	out, err := secrets.Run(ctx, []string{binary, "--version"}, nil, runTimeout, "iron-proxy", "iron-proxy --version timed out", nil)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(out.Stdout)
	if text == "" {
		text = strings.TrimSpace(out.Stderr)
	}
	if text != "" && settled && version != "" {
		e.mu.Lock()
		e.versions[binary] = stamped[string]{version: version, held: text}
		e.mu.Unlock()
	}
	return text
}

// quick runs a short command and returns its output and exit status
func quick(ctx context.Context, timeout time.Duration, argv ...string) (secrets.Output, error) {
	return secrets.Run(ctx, argv, nil, timeout, argv[0], strings.Join(argv, " ")+" timed out", nil)
}

func failed(out secrets.Output, err error) string {
	if err != nil {
		return err.Error()
	}
	if text := strings.TrimSpace(out.Stderr); text != "" {
		return text
	}
	return fmt.Sprintf("exit status %d", out.Code)
}

// Authority returns the certificate and key paths for the authority that signs the proxy certificates. When either file is missing or
// force is true, it makes a new pair with the host openssl, valid for ten years
func (e *Egress) Authority(ctx context.Context, cfg *config.Config, force bool) (string, string, error) {
	dir, err := e.dir(cfg, true)
	if err != nil {
		return "", "", err
	}
	crt, key := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if fsx.IsFile(crt) && fsx.IsFile(key) && !force {
		return crt, key, nil
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		return "", "", errors.New("openssl is not on your PATH, and the key proxy needs it to make its CA certificate. Install OpenSSL, such as with `apt install openssl` or `brew install openssl`.")
	}
	scratch, err := os.MkdirTemp("", "icebath-proxy-ca-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(scratch)
	tmpKey, tmpCrt := filepath.Join(scratch, "ca.key"), filepath.Join(scratch, "ca.crt")
	if out, err := quick(ctx, time.Minute, "openssl", "genrsa", "-out", tmpKey, "4096"); err != nil || out.Code != 0 {
		return "", "", fmt.Errorf("`openssl genrsa` failed: %s", failed(out, err))
	}
	if out, err := quick(ctx, time.Minute, "openssl", "req", "-x509", "-new", "-nodes", "-key", tmpKey, "-sha256", "-days", "3650", "-subj",
		"/CN=icebath iron-proxy CA", "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign", "-out", tmpCrt); err != nil || out.Code != 0 {
		return "", "", fmt.Errorf("`openssl req` failed: %s", failed(out, err))
	}
	keyBytes, err := os.ReadFile(tmpKey)
	if err != nil {
		return "", "", err
	}
	if err := fsx.Write(key, keyBytes, 0o600); err != nil {
		return "", "", err
	}
	crtBytes, err := os.ReadFile(tmpCrt)
	if err != nil {
		return "", "", err
	}
	if err := fsx.Write(crt, crtBytes, 0o644); err != nil {
		return "", "", err
	}
	log.Info().Msg("Generated iron-proxy CA at " + crt)
	return crt, key, nil
}

// Mint returns an opaque token: a prefix that the user recognizes, then 128 random bits in hex
func Mint(prefix string) string {
	return prefix + "-" + strs.Random(16)
}

// textOf returns the file text without a byte order mark or surrounding space, or an empty string when the file cannot be read
func textOf(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
}

func (e *Egress) managementPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "management.token")
}

// Management returns the bearer key for the daemon management API. It mints the key on the first call and when force is true
func (e *Egress) Management(cfg *config.Config, force bool) (string, error) {
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.managementPath(cfg)
	if !force {
		if existing := textOf(path); existing != "" {
			return existing, nil
		}
	}
	token := Mint("icebath-mgmt")
	return token, fsx.Write(path, []byte(token), 0o600)
}

// listen splits a listen address into its host and port. An empty host means loopback
func listen(address string) (string, int, bool) {
	at := strings.LastIndex(address, ":")
	if at < 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(address[at+1:])
	if err != nil {
		return "", 0, false
	}
	host := address[:at]
	if host == "" {
		host = "127.0.0.1"
	}
	return host, port, true
}

func (e *Egress) configPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "proxy.yaml")
}

// configListen returns the host and port from the first key in keys that the proxy.yaml section sets
func (e *Egress) configListen(path, section string, keys ...string) (string, int, bool) {
	block := e.sections(path)[section]
	for _, key := range keys {
		if value := block[key]; value != "" {
			return listen(value)
		}
	}
	return "", 0, false
}

// sections returns the text values that each section in the proxy.yaml at path sets, by section and key. It reads the file again after
// the file version changes, and on every call while the file changed a moment ago. It returns nil when the file is missing or cannot be
// parsed
func (e *Egress) sections(path string) map[string]map[string]string {
	version, settled := fsx.Settled(path)
	if version == "" {
		e.mu.Lock()
		delete(e.listens, path)
		e.mu.Unlock()
		return nil
	}
	e.mu.Lock()
	known, ok := e.listens[path]
	e.mu.Unlock()
	if ok && known.of(version, settled) {
		return known.held
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	sections := map[string]map[string]string{}
	for name, value := range doc {
		block, _ := value.(map[string]any)
		texts := map[string]string{}
		for key, setting := range block {
			if text, ok := setting.(string); ok {
				texts[key] = text
			}
		}
		sections[name] = texts
	}
	e.mu.Lock()
	if settled {
		e.listens[path] = stamped[map[string]map[string]string]{version: version, held: sections}
	} else {
		delete(e.listens, path)
	}
	e.mu.Unlock()
	return sections
}

// target returns the address where the daemon listens for sandboxes: the address from proxy.yaml, otherwise loopback on the default
// port
func (e *Egress) target(cfg *config.Config) (string, int) {
	if host, port, ok := e.configListen(e.configPath(cfg), "proxy", "tunnel_listen", "http_listen"); ok {
		return host, port
	}
	return "127.0.0.1", 9090
}

// reloadErrors maps the management API statuses that a reload explains to their messages
var reloadErrors = map[int]string{
	422: "iron-proxy refused the new rules and keeps running with its current rules. It said: {body}",
	401: "iron-proxy refused the key icebath manages it with, because it started with another one. Restart it in /proxy.",
}

// Reload makes the running daemon read its rules from proxy.yaml again through its management API. When the daemon refuses the new
// file, it keeps running with its current rules
func (e *Egress) Reload(ctx context.Context, cfg *config.Config) error {
	if pid := e.pid(cfg); pid == 0 || !e.alive(cfg, pid) {
		return errors.New("The key proxy is not running, so there is nothing to reload. Start it in /proxy.")
	}
	host, port, ok := e.configListen(e.configPath(cfg), "management", "listen")
	if !ok {
		return errors.New("proxy.yaml was written before reloads worked, so the running proxy cannot reload. Set it up again in /proxy, then restart it this one time.")
	}
	token := textOf(e.managementPath(cfg))
	if token == "" {
		return errors.New("The key icebath manages the proxy with is missing. Set it up again in /proxy, then restart it.")
	}
	return reload(ctx, host, port, token)
}

// reload sends the reload request with the management key to the management API at the host and port. The client goes direct and
// refuses every redirect, so the key never leaves the management address, and a redirect answer fails with its status like any other
// unexpected answer
func reload(ctx context.Context, host string, port int, token string) error {
	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s/v1/reload", net.JoinHostPort(host, strconv.Itoa(port))), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: httpx.Dial},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("The key proxy did not answer at %s:%d: %v. If it started before reloads worked, restart it once in /proxy.", host, port, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 500))
	if response.StatusCode >= 400 {
		message, ok := reloadErrors[response.StatusCode]
		if !ok {
			message = "iron-proxy could not reload, and answered {code}: {body}"
		}
		return errors.New(strings.NewReplacer("{code}", strconv.Itoa(response.StatusCode), "{body}", string(body)).Replace(message))
	}
	return fmt.Errorf("iron-proxy answered the reload with the unexpected status %d.", response.StatusCode)
}

// defaultListen returns the default daemon listen address: the Docker bridge on Linux, so sandboxes reach the daemon, otherwise
// loopback. The daemon never listens on every interface
func (e *Egress) defaultListen(ctx context.Context, port int) string {
	if runtime.GOOS == "linux" {
		if bridge := bridgeAddress(ctx); bridge != "" {
			return fmt.Sprintf("%s:%d", bridge, port)
		}
		log.Warn().Msg("No docker bridge (docker0) was found, so iron-proxy listens on loopback only. Docker sandboxes can't reach the " +
			"proxy until it is restarted with docker running.")
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// sharedSpace and reserved check a reported bridge address: the shared address space counts as private, and a bridge address is never
// in a reserved range
var (
	sharedSpace = netip.MustParsePrefix("100.64.0.0/10")
	reserved    = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("240.0.0.0/4")}
)

// bridgeAddress returns the docker0 IPv4 address once it checks that the address is private, so a hostile ip program on the search
// path cannot pick where the proxy binds
func bridgeAddress(ctx context.Context) string {
	out, err := quick(ctx, 2*time.Second, "ip", "-4", "-o", "addr", "show", "docker0")
	if err != nil || out.Code != 0 {
		return ""
	}
	candidate := ""
	for line := range strings.Lines(out.Stdout) {
		parts := strings.Fields(line)
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "inet" {
				candidate, _, _ = strings.Cut(parts[i+1], "/")
				break
			}
		}
		if candidate != "" {
			break
		}
	}
	addr, err := netip.ParseAddr(candidate)
	if err != nil || !addr.Is4() {
		return ""
	}
	global := !sharedSpace.Contains(addr) && !addr.IsPrivate()
	odd := slices.ContainsFunc(reserved, func(p netip.Prefix) bool { return p.Contains(addr) })
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || odd || global {
		log.Warn().Msgf("The docker bridge address %s that `ip` reported looks wrong, so iron-proxy is not bound to it.", candidate)
		return ""
	}
	return addr.String()
}

// Plan has the inputs for proxy.yaml
type Plan struct {
	Mappings  []Mapping
	CA, Key   string
	Port      int
	Hosts     []string
	DenyCIDRs []string
	// DenySet reports whether the settings set their own list of networks to refuse. An empty list allows every network
	DenySet bool
}

// Build returns the proxy.yaml document: the host allowlist, the token swaps, the listeners and the certificate. The real keys come from
// the daemon environment and never from this file
func (e *Egress) Build(ctx context.Context, plan Plan) map[string]any {
	port := cmpPort(plan.Port)
	hosts := slices.Clone(DefaultHosts)
	if plan.Hosts != nil {
		hosts = slices.Clone(plan.Hosts)
	}
	for _, m := range plan.Mappings {
		hosts = append(hosts, m.Hosts...)
	}
	hosts = strs.Unique(hosts)
	deny := slices.Clone(DefaultDenyCIDRs)
	if plan.DenySet {
		deny = append([]string{}, plan.DenyCIDRs...)
	}
	var rules []any
	for _, m := range plan.Mappings {
		headers := m.Headers
		if len(headers) == 0 {
			headers = []string{"Authorization"}
		}
		var on []any
		for _, h := range m.Hosts {
			on = append(on, map[string]any{"host": h})
		}
		rules = append(rules, map[string]any{
			"source":  map[string]any{"type": "env", "var": m.Env},
			"replace": map[string]any{"proxy_value": m.Token, "match_headers": headers, "match_query": true, "match_body": false, "require": true},
			"rules":   on,
		})
	}
	primary := e.defaultListen(ctx, port)
	bind := primary[:strings.LastIndex(primary, ":")]
	return map[string]any{
		"dns": map[string]any{"listen": "127.0.0.1:0", "proxy_ip": "127.0.0.1"},
		"proxy": map[string]any{
			"tunnel_listen": primary, "http_listen": fmt.Sprintf("%s:%d", bind, port+1), "https_listen": "127.0.0.1:0",
			"max_request_body_bytes": 16 * 1024 * 1024, "max_response_body_bytes": 0, "upstream_response_header_timeout": "120s", "upstream_deny_cidrs": deny,
		},
		"metrics":    map[string]any{"listen": "127.0.0.1:0"},
		"management": map[string]any{"listen": fmt.Sprintf("127.0.0.1:%d", port+managementOffset), "api_key_env": ManagementKeyEnv},
		"tls":        map[string]any{"ca_cert": plan.CA, "ca_key": plan.Key, "cert_cache_size": 1000, "leaf_cert_expiry_hours": 168},
		"transforms": []any{
			map[string]any{"name": "allowlist", "config": map[string]any{"domains": hosts}},
			map[string]any{"name": "secrets", "config": map[string]any{"secrets": rules}},
		},
		"log": map[string]any{"level": "info"},
	}
}

// cmpPort returns port, or 9090 when port is zero
func cmpPort(port int) int {
	if port == 0 {
		return 9090
	}
	return port
}

// Audit creates the audit log ahead of the daemon with mode 0600
func Audit(path string) error {
	f, err := appendPrivate(path)
	if err != nil {
		return fmt.Errorf("The audit log %s could not be made readable only by you: %v. Move the file there, or change its permissions, then try again.", path, err)
	}
	return f.Close()
}

// WriteConfig writes proxy.yaml with mode 0600 from the start
func (e *Egress) WriteConfig(cfg *config.Config, doc map[string]any) (string, error) {
	data, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.configPath(cfg)
	e.mu.Lock()
	delete(e.listens, path)
	e.mu.Unlock()
	return path, fsx.Write(path, data, 0o600)
}

func (e *Egress) mappingsPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "mappings.json")
}

// WriteMappings saves the tokens that sandboxes see in mappings.json
func (e *Egress) WriteMappings(cfg *config.Config, mappings []Mapping) (string, error) {
	for i := range mappings {
		for _, list := range []*[]string{&mappings[i].Hosts, &mappings[i].Headers, &mappings[i].Aliases} {
			if *list == nil {
				*list = []string{}
			}
		}
	}
	if mappings == nil {
		mappings = []Mapping{}
	}
	data, err := json.MarshalIndent(map[string]any{"version": 1, "tokens": mappings}, "", "  ")
	if err != nil {
		return "", err
	}
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.mappingsPath(cfg)
	e.mu.Lock()
	delete(e.mapped, path)
	e.mu.Unlock()
	return path, fsx.Write(path, data, 0o600)
}

// Mappings returns the tokens in mappings.json, or nil when the file cannot be read. It reads the file again after the file version
// changes, and on every call while the file changed a moment ago, so a removed token stops mapping at once. Each call gets its own copy
// of every list
func (e *Egress) Mappings(cfg *config.Config) []Mapping {
	path := e.mappingsPath(cfg)
	version, settled := fsx.Settled(path)
	if version != "" {
		e.mu.Lock()
		known, ok := e.mapped[path]
		e.mu.Unlock()
		if ok && known.of(version, settled) {
			return cloned(known.held)
		}
	} else {
		e.mu.Lock()
		delete(e.mapped, path)
		e.mu.Unlock()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn().Msgf("Failed to read iron-proxy mappings.json: %v", err)
		}
		return nil
	}
	var doc struct {
		Tokens []json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc); err != nil {
		log.Warn().Msgf("Failed to read iron-proxy mappings.json: %v", err)
		return nil
	}
	var out []Mapping
	for _, raw := range doc.Tokens {
		var m Mapping
		if json.Unmarshal(raw, &m) != nil || m.Token == "" || m.Env == "" {
			continue
		}
		if len(m.Headers) == 0 {
			m.Headers = []string{"Authorization"}
		}
		out = append(out, m)
	}
	e.mu.Lock()
	if settled && version != "" {
		e.mapped[path] = stamped[[]Mapping]{version: version, held: cloned(out)}
	} else {
		delete(e.mapped, path)
	}
	e.mu.Unlock()
	return out
}

// cloned returns a copy of the mappings with a copy of each list in every mapping
func cloned(mappings []Mapping) []Mapping {
	if mappings == nil {
		return nil
	}
	out := make([]Mapping, len(mappings))
	for i, m := range mappings {
		m.Hosts, m.Headers, m.Aliases = slices.Clone(m.Hosts), slices.Clone(m.Headers), slices.Clone(m.Aliases)
		out[i] = m
	}
	return out
}

// present returns the given names as a set. When names is nil, it returns every variable with a value in the profile environment
func present(cfg *config.Config, names []string) map[string]bool {
	out := map[string]bool{}
	if names != nil {
		for _, name := range names {
			out[name] = true
		}
		return out
	}
	for name, value := range cfg.Environ() {
		if value != "" {
			out[name] = true
		}
	}
	return out
}

// Discover mints a fresh token for every known provider with its variable or an alias set
func Discover(cfg *config.Config, names []string) []Mapping {
	set := present(cfg, names)
	var out []Mapping
	for _, p := range append(slices.Clone(bearers), headered...) {
		if !set[p.env] && !slices.ContainsFunc(p.aliases, func(a string) bool { return set[a] }) {
			continue
		}
		headers := p.headers
		if headers == nil {
			headers = []string{"Authorization"}
		}
		out = append(out, Mapping{Token: Mint(strings.ReplaceAll(strings.ToLower(p.env), "_api_key", "")), Env: p.env, Hosts: slices.Clone(p.hosts),
			Headers: slices.Clone(headers), Aliases: slices.Clone(p.aliases)})
	}
	return out
}

// Uncovered returns each provider credential in Uncoverable with a value. A header swap cannot replace these credentials
func Uncovered(cfg *config.Config, names []string) []string {
	set := present(cfg, names)
	var out []string
	for _, name := range Uncoverable {
		if set[name] {
			out = append(out, name)
		}
	}
	return out
}

// Merge returns the discovered mappings with the discovered hosts, and gives each mapping the token from an existing mapping for the
// same variable. A rotation mints every token again
func Merge(existing, discovered []Mapping, rotate bool) []Mapping {
	kept := map[string]Mapping{}
	if !rotate {
		for _, m := range existing {
			kept[m.Env] = m
		}
	}
	out := make([]Mapping, 0, len(discovered))
	for _, d := range discovered {
		if prev, ok := kept[d.Env]; ok {
			d.Token = prev.Token
		}
		out = append(out, d)
	}
	return out
}

// Backup copies mappings.json next to itself before a rotation, so the user can recover the tokens by hand. It returns an empty path
// when there is no file to copy
func (e *Egress) Backup(cfg *config.Config) (string, error) {
	source := e.mappingsPath(cfg)
	if !fsx.IsFile(source) {
		return "", nil
	}
	backup := source + ".rotated-" + time.Now().Format("20060102T150405")
	return backup, fsx.Copy(source, backup)
}

func (e *Egress) pidPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "iron-proxy.pid")
}

func (e *Egress) noncePath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "iron-proxy.nonce")
}

// pid returns the process id from the pidfile, or 0 when there is no pidfile
func (e *Egress) pid(cfg *config.Config) int {
	pid, err := strconv.Atoi(textOf(e.pidPath(cfg)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// persistedNonce returns the daemon stamp from disk, or an empty string when the stamp file is missing, unreadable or owned by another
// user
func (e *Egress) persistedNonce(cfg *config.Config) string {
	f, err := openNoFollow(e.noncePath(cfg), os.O_RDONLY, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, ours, err := owner(f); err != nil || !ours {
		return ""
	}
	buf := make([]byte, nonceRead)
	n, _ := f.Read(buf)
	return strings.TrimSpace(strings.ToValidUTF8(string(buf[:n]), ""))
}

// alive reports whether the pid is a live iron-proxy. The daemon stamp sets the daemon apart from another process that took the same pid
// later
func (e *Egress) alive(cfg *config.Config, pid int) bool {
	if pid <= 0 || !exists(pid) {
		return false
	}
	e.mu.Lock()
	candidates := []string{e.nonces[e.Dir(cfg)]}
	e.mu.Unlock()
	candidates = append(candidates, e.persistedNonce(cfg))
	if env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil {
		for _, nonce := range candidates {
			if nonce != "" && bytes.Contains(env, []byte(NonceEnv+"="+nonce)) {
				return true
			}
		}
	}
	if fsx.IsFile("/proc/self/cmdline") {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			return !errors.Is(err, os.ErrNotExist)
		}
		argv0, _, _ := bytes.Cut(cmdline, []byte{0})
		return strings.HasPrefix(filepath.Base(string(argv0)), "iron-proxy")
	}
	if out, err := quick(context.Background(), 2*time.Second, "ps", "-p", strconv.Itoa(pid), "-o", "comm="); err == nil && out.Code == 0 {
		return strings.HasPrefix(filepath.Base(strings.TrimSpace(out.Stdout)), "iron-proxy")
	}
	return true
}

// listening reports whether something accepts connections at the address
func listening(host string, port int) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// Status reports the profile proxy state without changing anything
func (e *Egress) Status(ctx context.Context, cfg *config.Config) Status {
	host, port := e.target(cfg)
	status := Status{Port: port}
	if status.Binary = e.Find(ctx, cfg, false); status.Binary != "" {
		status.Version = e.Version(ctx, status.Binary)
	}
	if path := e.configPath(cfg); fsx.IsFile(path) {
		status.Config = path
	}
	if path := filepath.Join(e.Dir(cfg), "ca.crt"); fsx.IsFile(path) {
		status.Authority = path
	}
	if pid := e.pid(cfg); pid != 0 && e.alive(cfg, pid) {
		status.PID, status.Listening = pid, listening(host, port)
	}
	return status
}

// tail returns the last lines from the daemon log
func tail(path string, lines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "(no log file)"
		}
		return fmt.Sprintf("(could not read log: %v)", err)
	}
	if len(data) > 8192 {
		data = data[len(data)-8192:]
	}
	all := strings.Split(strings.TrimSuffix(strings.ToValidUTF8(string(data), "�"), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// Start sets how a daemon starts
type Start struct {
	Install bool
	// Bitwarden fetches fresh mapped keys from Bitwarden. Fallback lets a key that Bitwarden lacks come from the profile environment
	Bitwarden, Fallback bool
}

// Start starts iron-proxy with proxy.yaml as a daemon in a new session, and does nothing while a daemon runs. When the context ends,
// Start stops waiting for the daemon
func (e *Egress) Start(ctx context.Context, cfg *config.Config, start Start) (Status, error) {
	if pid := e.pid(cfg); pid != 0 && e.alive(cfg, pid) {
		return e.Status(ctx, cfg), nil
	}
	binary := e.Find(ctx, cfg, start.Install)
	if binary == "" {
		return Status{}, errors.New("iron-proxy is not installed. Turn on Hide in /proxy, which installs it.")
	}
	path := e.configPath(cfg)
	if !fsx.IsFile(path) {
		return Status{}, fmt.Errorf("There is no proxy.yaml at %s. Turn on Hide in /proxy first.", path)
	}
	env, err := e.daemonEnv(ctx, cfg, start)
	if err != nil {
		return Status{}, err
	}
	if _, _, ok := e.configListen(path, "management", "listen"); ok {
		token, err := e.Management(cfg, false)
		if err != nil {
			return Status{}, err
		}
		env[ManagementKeyEnv] = token
	}
	nonce := strs.Random(32)
	dir, err := e.dir(cfg, true)
	if err != nil {
		return Status{}, err
	}
	e.mu.Lock()
	e.nonces[dir] = nonce
	e.mu.Unlock()
	env[NonceEnv] = nonce
	logPath := filepath.Join(dir, LogFile)
	cmd, err := spawn(cfg, binary, path, env, logPath)
	if err != nil {
		return Status{}, err
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	pidfile := e.pidPath(cfg)
	if err := e.writePid(cfg, pidfile, cmd.Process.Pid, nonce); err != nil {
		stopChild(cmd, exited, 2*time.Second)
		return Status{}, err
	}
	abort := func(text string, kill bool) error {
		last := tail(logPath, 20)
		if kill {
			stopChild(cmd, exited, 2*time.Second)
		}
		_ = os.Remove(pidfile)
		return fmt.Errorf("%s The last lines of its log:\n%s", text, last)
	}
	host, port := e.target(cfg)
	deadline := time.Now().Add(startupGrace)
	for {
		select {
		case <-exited:
			return Status{}, abort(fmt.Sprintf("iron-proxy stopped as soon as it started, with exit code %d.", proc.ExitCode(cmd.ProcessState)), false)
		case <-ctx.Done():
			stopChild(cmd, exited, 2*time.Second)
			_ = os.Remove(pidfile)
			return Status{}, errors.New("The wait for iron-proxy to start was interrupted.")
		default:
		}
		if listening(host, port) {
			log.Info().Msgf("Started iron-proxy pid=%d config=%s", cmd.Process.Pid, path)
			return e.Status(ctx, cfg), nil
		}
		if !time.Now().Before(deadline) {
			return Status{}, abort(fmt.Sprintf("iron-proxy did not listen on %s:%d within %s, so it was stopped.", host, port, strs.Span(startupGrace)), true)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// writePid writes the pidfile when there is no pidfile yet, and writes the stamp next to it. It refuses a link and a file that another
// user owns, and replaces a stale pidfile once
func (e *Egress) writePid(cfg *config.Config, pidfile string, pid int, nonce string) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	f, err := openNoFollow(pidfile, flags, 0o600)
	if errors.Is(err, os.ErrExist) {
		if existing := e.pid(cfg); existing != 0 && e.alive(cfg, existing) {
			return fmt.Errorf("Another start of iron-proxy seems to be running as process %d, recorded in %s. Stop it in /proxy if that proxy is stuck.", existing, pidfile)
		}
		_ = os.Remove(pidfile)
		f, err = openNoFollow(pidfile, flags, 0o600)
	}
	if err != nil {
		return fmt.Errorf("The process file %s could not be written: %v. Remove it yourself, then try again.", pidfile, err)
	}
	uid, ours, err := owner(f)
	if err != nil {
		f.Close()
		return err
	}
	if !ours {
		f.Close()
		return fmt.Errorf("The process file %s belongs to the user %s, not to you. Remove it, then try again.", pidfile, uid)
	}
	_, err = f.WriteString(strconv.Itoa(pid))
	f.Close()
	if err != nil {
		return err
	}
	_ = fsx.Write(e.noncePath(cfg), []byte(nonce), 0o600)
	return nil
}

// authorities lists the profile environment variables that set the authorities the daemon trusts for its outgoing connections
var authorities = []string{"SSL_CERT_FILE", "SSL_CERT_DIR"}

// daemonEnv returns the daemon environment: the machine variables, the authorities that the profile trusts, and the real keys for the
// mappings from the profile environment or fresh from Bitwarden. It never includes a variable that would send the daemon traffic
// through another proxy
func (e *Egress) daemonEnv(ctx context.Context, cfg *config.Config, start Start) (map[string]string, error) {
	env := proc.Machine()
	for _, name := range authorities {
		if value, ok := cfg.LookupEnv(name); ok {
			env[name] = value
		}
	}
	needed := map[string]bool{}
	aliases := map[string][]string{}
	for _, m := range e.Mappings(cfg) {
		needed[m.Env] = true
		if len(m.Aliases) > 0 {
			aliases[m.Env] = m.Aliases
		}
	}
	for name := range needed {
		if value, ok := cfg.LookupEnv(name); ok {
			env[name] = value
			continue
		}
		for _, alias := range aliases[name] {
			if value := cfg.Getenv(alias); value != "" {
				env[name] = value
				break
			}
		}
	}
	if start.Bitwarden {
		if err := e.refresh(ctx, cfg, env, needed, start.Fallback); err != nil {
			return nil, err
		}
	}
	for _, name := range recursion {
		delete(env, name)
	}
	if _, set := env["NO_COLOR"]; !set {
		env["NO_COLOR"] = "1"
	}
	return env, nil
}

// shortfall returns an error with text unless fallback is true. With fallback, it logs the warning and returns nil
func shortfall(fallback bool, text, warning string) error {
	if !fallback {
		return errors.New(text)
	}
	log.Warn().Msg(warning)
	return nil
}

// refresh overwrites the needed keys in env with values that it fetches from Bitwarden now, without the cache. Only the mapped names
// enter env
func (e *Egress) refresh(ctx context.Context, cfg *config.Config, env map[string]string, needed map[string]bool, fallback bool) error {
	host := e.secrets.Host()
	source, ok := host.Source(cfg, Bitwarden)
	if !ok {
		return shortfall(fallback, "Bitwarden is not there to give the proxy its keys, and Fallback is off. Set Source to Environment in "+
			"/proxy, or turn on Fallback there.",
			"Bitwarden is not available to refresh the proxy's keys, falling back to the profile's environment (allow_env_fallback=true).")
	}
	token := strings.TrimSpace(host.Existing(cfg)[host.TokenEnv(cfg, source.Spec())])
	if configured, _ := host.Configured(cfg, source); token == "" || !configured {
		return shortfall(fallback, "Source is Bitwarden, but its access token variable or its project is not set. Set both, set Source to "+
			"Environment in /proxy, or turn on Fallback there.",
			"credential_source=bitwarden but the access token variable or project_id is empty, so the proxy falls back to the parent environment (allow_env_fallback=true).")
	}
	result := host.Fetch(ctx, cfg, source, true)
	if !result.OK() {
		return errors.New(result.Error)
	}
	var missing []string
	for name := range needed {
		if value, ok := result.Secrets[name]; ok {
			env[name] = value
		} else {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		if err := shortfall(fallback, fmt.Sprintf("Bitwarden has no secrets for %s. Add them to your Bitwarden project, read keys from the "+
			"environment by setting the proxy up again without Bitwarden, or turn on Fallback, both in /proxy.", strings.Join(missing, ", ")),
			fmt.Sprintf("Bitwarden has no secrets for %v, so the proxy falls back to the host environment for those names (allow_env_fallback=true).", missing)); err != nil {
			return err
		}
	}
	if len(result.Warnings) > 0 {
		log.Warn().Msgf("Bitwarden gave %d warnings while it refreshed the keys. Fetch from Bitwarden in /secrets to see them.",
			len(result.Warnings))
	}
	return nil
}

// forget removes the pidfile and the daemon stamp
func (e *Egress) forget(cfg *config.Config) error {
	if err := os.Remove(e.pidPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(e.noncePath(cfg))
	e.mu.Lock()
	delete(e.nonces, e.Dir(cfg))
	e.mu.Unlock()
	return nil
}

// Stop stops the daemon and reports whether it was running. It sends a terminate signal, then a kill after five seconds unless the pid
// went to another process
func (e *Egress) Stop(cfg *config.Config) (bool, error) {
	pid := e.pid(cfg)
	if pid == 0 || !e.alive(cfg, pid) {
		return false, e.forget(cfg)
	}
	before := started(pid)
	if err := signal(pid, false); err != nil {
		if !gone(err) {
			return false, err
		}
		return false, e.forget(cfg)
	}
	deadline := time.Now().Add(5 * time.Second)
	exited := false
	for time.Now().Before(deadline) {
		if !e.alive(cfg, pid) {
			exited = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !exited {
		after := started(pid)
		if (before != "" && after != "" && before != after) || !e.alive(cfg, pid) {
			log.Warn().Msgf("The pid %d of iron-proxy went to another process before it could be killed, so nothing was killed.", pid)
		} else if err := signal(pid, true); err != nil && !gone(err) {
			return false, err
		}
	}
	if err := e.forget(cfg); err != nil {
		return false, err
	}
	log.Info().Msgf("Stopped iron-proxy pid=%d", pid)
	return true, nil
}

// started returns the process start time from its Linux stat file, or an empty string on other systems
func started(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	text := string(data)
	at := strings.LastIndex(text, ")")
	if at < 0 {
		return ""
	}
	if fields := strings.Fields(text[at+1:]); len(fields) > 19 {
		return fields[19]
	}
	return ""
}

// appendPrivate opens the path for appending with mode 0600 and refuses a link
func appendPrivate(path string) (*os.File, error) {
	f, err := openNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// spawn starts the daemon in a new session and appends its output to its private log, which this user must own. logs.Capture first
// turns over the output from the previous daemon, like every log for a program that outlives icebath, and keeps the log within its size
// limit while it grows
func spawn(cfg *config.Config, binary, path string, env map[string]string, logPath string) (*exec.Cmd, error) {
	out, err := logs.Capture(cfg, logPath)
	if err != nil {
		return nil, fmt.Errorf("The log %s of iron-proxy could not be written: %v. Remove it yourself, then try again.", logPath, err)
	}
	defer out.Close()
	uid, ours, err := owner(out)
	if err != nil {
		return nil, err
	}
	if !ours {
		return nil, fmt.Errorf("The log %s of iron-proxy belongs to the user %s, not to you, so icebath does not write it. Remove it, then try again.", logPath, uid)
	}
	cmd := exec.Command(binary, "-config", path)
	cmd.Env = proc.Environ(env)
	cmd.Stdout, cmd.Stderr = out, out
	terminal.NewSession(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("iron-proxy could not be started: %v", err)
	}
	return cmd, nil
}

// stopChild terminates a child that this process started, and kills it after the grace period. exited closes after the single wait on
// the child returns
func stopChild(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
	if cmd.Process == nil || terminate(cmd.Process) != nil {
		return
	}
	select {
	case <-exited:
	case <-time.After(grace):
		cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(grace):
		}
	}
}
