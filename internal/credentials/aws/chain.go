package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Renewal windows before credential expiry: advisory refreshes proactively, mandatory blocks stale use.
const (
	advisory  = 15 * time.Minute
	mandatory = 10 * time.Minute
)

// ErrNoCredentials is returned when no source in the AWS credential chain yields credentials.
var ErrNoCredentials = errors.New("No AWS sign-in was found. Run `aws sso login` or `aws configure`, or set AWS_PROFILE.")

// Error describes a credential resolution error from a specific AWS chain source.
type Error struct {
	Source  string
	Message string
	Err     error
}

func (e *Error) Error() string {
	message := strs.Sentence(e.Message)
	if where := sourceWords()[e.Source]; where != "" && !strings.Contains(message, where) {
		return message + " The AWS credentials came " + where + "."
	}
	return message
}

// sourceWords maps AWS chain source keys to human-readable descriptions appended to error messages.
var sourceWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"env": "from environment variables", "custom-process": "from credential_process", "sso": "from AWS SSO",
		"container-role": "from the container role", "iam-role": "from the instance role", "assume-role": "from an assumed role",
		"assume-role-with-web-identity": "from a web identity role", "shared-credentials-file": "from the AWS credentials file",
		"config-file": "from the AWS config file"}
})

func (e *Error) Unwrap() error { return e.Err }

// ServiceError represents an error response from an AWS STS or SSO API call.
type ServiceError struct {
	Operation  string
	StatusCode int
	Code       string
	Message    string
}

func (e *ServiceError) Error() string {
	return fmt.Sprintf("AWS refused %s with %s: %s", e.Operation, e.Code, strings.TrimSuffix(strings.TrimSpace(e.Message), ".")+".")
}

// Provider retrieves and optionally refreshes AWS credentials.
type Provider interface {
	Retrieve(ctx context.Context) (Keys, error)
}

type static struct{ keys Keys }

func (s static) Retrieve(context.Context) (Keys, error) { return s.keys, nil }

// refreshing caches temporary AWS keys and refreshes them inside the advisory/mandatory expiry windows.
type refreshing struct {
	mu    sync.Mutex
	fetch func(ctx context.Context) (Keys, error)
	keys  Keys
	have  bool
}

func renewing(fetch func(ctx context.Context) (Keys, error), initial *Keys) *refreshing {
	r := &refreshing{fetch: fetch}
	if initial != nil {
		r.keys, r.have = *initial, true
	}
	return r
}

func (r *refreshing) Retrieve(ctx context.Context) (Keys, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.have && (r.keys.Expires.IsZero() || r.keys.Expires.Sub(now) > advisory) {
		return r.keys, nil
	}
	fresh, err := r.fetch(ctx)
	if err == nil && !fresh.Valid() {
		err = &Error{Source: fresh.Source, Message: "The renewed AWS credentials lack the access key ID or the secret access key."}
	}
	if err != nil {
		if r.have && r.keys.Expires.Sub(now) > mandatory {
			return r.keys, nil
		}
		return Keys{}, err
	}
	r.keys, r.have = fresh, true
	if !fresh.Expires.IsZero() && !fresh.Expires.After(time.Now()) {
		return Keys{}, &Error{Source: fresh.Source, Message: "The AWS credentials were renewed, but the new credentials have already expired."}
	}
	return r.keys, nil
}

// Options configures AWS credential and endpoint resolution for a Chain.
type Options struct {
	// AWS profile name; defaults to AWS_PROFILE or "default". Setting this disables env var keys.
	Profile string
	// Explicit shared credentials and config file paths; setting either disables env var keys.
	CredentialsFile string
	ConfigFile      string
	// Disables EC2 Instance Metadata Service lookups.
	NoIMDS bool
	// Prompts for an MFA token when assuming a role with mfa_serial; nil uses NoMFA.
	MFA func(ctx context.Context, prompt string) (string, error)
	// Reads profile-scoped environment variables including proxy and CA settings; nil disables env lookups.
	Lookup func(name string) (string, bool)
	// Returns the full environment map passed to credential_process; nil uses the machine environment.
	Environ func() map[string]string
	// Explicit FIPS and dual-stack overrides that take precedence over env vars and AWS profile settings.
	FIPS, DualStack *bool
	Switch          string
}

// Chain resolves AWS credentials using the standard SDK chain and reuses the winning provider.
type Chain struct {
	s      *session
	mu     sync.Mutex
	source Provider
	name   string
}

func NewChain(opts Options) *Chain {
	if opts.Lookup == nil {
		opts.Lookup = func(string) (string, bool) { return "", false }
	}
	if opts.Environ == nil {
		opts.Environ = func() map[string]string { return proc.Machine() }
	}
	if opts.MFA == nil {
		opts.MFA = NoMFA
	}
	return &Chain{s: &session{opts: opts, http: httpx.Client(Getenv(opts.Lookup), 0)}}
}

// Getenv adapts a Lookup callback into an httpx.Env getter.
func Getenv(lookup func(name string) (string, bool)) httpx.Env {
	return func(name string) string {
		value, _ := lookup(name)
		return value
	}
}

func (c *Chain) Retrieve(ctx context.Context) (Keys, error) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	if source == nil {
		resolved, name, err := resolve(ctx, c.s)
		if err != nil {
			return Keys{}, err
		}
		c.mu.Lock()
		if c.source == nil {
			c.source, c.name = resolved, name
		}
		source = c.source
		c.mu.Unlock()
	}
	return source.Retrieve(ctx)
}

// Region returns the configured AWS region from environment variables or the active profile.
func (c *Chain) Region() string {
	return strings.TrimSpace(c.s.setting("AWS_DEFAULT_REGION", "region"))
}

// Profile returns the active AWS profile name.
func (c *Chain) Profile() string {
	return c.s.profileName()
}

// Planned returns the credential chain source name predicted from local env vars and shared AWS files without network or process calls.
// Returns maybe=true when IMDS is the only remaining candidate.
func (c *Chain) Planned() (string, bool) {
	c.mu.Lock()
	name := c.name
	c.mu.Unlock()
	if name != "" {
		return name, false
	}
	s := c.s
	useEnv := s.opts.Profile == "" && s.opts.CredentialsFile == "" && s.opts.ConfigFile == ""
	profile := s.profileName()
	f, err := s.shared()
	if err != nil {
		return "", false
	}
	p, err := s.profile(profile)
	if err != nil {
		return "", false
	}
	webToken := p["web_identity_token_file"]
	if v, ok := s.opts.Lookup("AWS_WEB_IDENTITY_TOKEN_FILE"); ok && useEnv {
		webToken = v
	}
	_, role := p["sso_role_name"]
	_, account := p["sso_account_id"]
	switch {
	case useEnv && s.env("AWS_ACCESS_KEY_ID") != "":
		return "env", false
	case assumes(f.merged[profile]):
		return "assume-role", false
	case webToken != "":
		return "assume-role-with-web-identity", false
	case role || account:
		return "sso", false
	case f.credentials[profile]["aws_access_key_id"] != "":
		return "shared-credentials-file", false
	case p["credential_process"] != "":
		return "custom-process", false
	case f.profiles[profile]["aws_access_key_id"] != "":
		return "config-file", false
	case s.has("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") || s.has("AWS_CONTAINER_CREDENTIALS_FULL_URI"):
		return "container-role", false
	case !s.imds().off:
		return "iam-role", true
	}
	return "", false
}

// Title returns a human-readable label for a credential chain source name.
func Title(link string) string {
	return cmp.Or(titles()[link], link)
}

var titles = sync.OnceValue(func() map[string]string {
	return map[string]string{"env": "AWS_ACCESS_KEY_ID", "custom-process": "credential_process", "sso": "AWS SSO",
		"container-role": "the container AWS role", "iam-role": "the instance AWS role", "assume-role": "an AWS role",
		"assume-role-with-web-identity": "an AWS web identity", "shared-credentials-file": "the AWS credentials file",
		"config-file": "the AWS config file"}
})

// session caches parsed AWS config/credentials files and file change stamps for one Chain.
type session struct {
	opts   Options
	http   *http.Client
	once   sync.Once
	files  *files
	failed error
	// File version stamp and settled flag captured when shared files were loaded.
	read    string
	settled bool
}

func (s *session) env(name string) string {
	v, _ := s.opts.Lookup(name)
	return v
}

func (s *session) has(name string) bool {
	_, ok := s.opts.Lookup(name)
	return ok
}

func (s *session) profileName() string {
	if s.opts.Profile != "" {
		return s.opts.Profile
	}
	for _, name := range []string{"AWS_DEFAULT_PROFILE", "AWS_PROFILE"} {
		if v := s.env(name); v != "" {
			return v
		}
	}
	return "default"
}

func (s *session) configOverride() string {
	return cmp.Or(strings.TrimSpace(s.opts.ConfigFile), s.env("AWS_CONFIG_FILE"))
}

func (s *session) credentialsOverride() string {
	return cmp.Or(strings.TrimSpace(s.opts.CredentialsFile), s.env("AWS_SHARED_CREDENTIALS_FILE"))
}

func (s *session) shared() (*files, error) {
	s.once.Do(func() {
		s.read, s.settled = s.changed()
		s.files, s.failed = load(s.configOverride(), s.credentialsOverride(), s.env)
	})
	return s.files, s.failed
}

// changed returns the combined version stamp of the shared config files and whether both are settled.
func (s *session) changed() (string, bool) {
	var out strings.Builder
	all := true
	for _, path := range []string{file(s.configOverride(), "config", s.env), file(s.credentialsOverride(), "credentials", s.env)} {
		version, settled := fsx.Settled(path)
		out.WriteString(version + ";")
		all = all && settled
	}
	return out.String(), all
}

// Stale reports whether the shared AWS config or credentials files changed or were unsettled when read.
func (c *Chain) Stale() bool {
	c.s.shared()
	now, _ := c.s.changed()
	return !c.s.settled || now != c.s.read
}

// profile returns the merged config and credentials map for name.
func (s *session) profile(name string) (map[string]string, error) {
	f, err := s.shared()
	if err != nil {
		return nil, err
	}
	if p, ok := f.merged[name]; ok {
		return p, nil
	}
	if name == "default" {
		return map[string]string{}, nil
	}
	return nil, &Error{Message: fmt.Sprintf("Your AWS config does not define profile %s.", name)}
}

// setting returns variable from env if set, otherwise key from the active AWS profile.
func (s *session) setting(variable, key string) string {
	if variable != "" {
		if v, ok := s.opts.Lookup(variable); ok {
			return v
		}
	}
	p, err := s.profile(s.profileName())
	if err != nil {
		return ""
	}
	return p[key]
}

func truthy(v string) bool { return strings.EqualFold(strings.TrimSpace(v), "true") }

// endpoint returns the configured custom endpoint URL and its source for service, following AWS precedence.
func (s *session) endpoint(service string) (string, string) {
	snake := strings.ReplaceAll(strings.ToLower(service), "-", "_")
	if v, ok := s.opts.Lookup("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS"); ok {
		if truthy(v) {
			return "", ""
		}
	} else if p, err := s.profile(s.profileName()); err == nil && truthy(p["ignore_configured_endpoint_urls"]) {
		return "", ""
	}
	if name := "AWS_ENDPOINT_URL_" + strings.ToUpper(snake); s.env(name) != "" {
		return s.env(name), name
	}
	if v := s.env("AWS_ENDPOINT_URL"); v != "" {
		return v, "AWS_ENDPOINT_URL"
	}
	p, err := s.profile(s.profileName())
	if err != nil {
		return "", ""
	}
	if section := p["services"]; section != "" {
		if f, err := s.shared(); err == nil {
			if svc, ok := f.services[section][snake]; ok && svc["endpoint_url"] != "" {
				return svc["endpoint_url"], "endpoint_url for " + snake + " in services section " + section + " of your AWS config"
			}
		}
	}
	if v := p["endpoint_url"]; v != "" {
		return v, "endpoint_url in AWS profile " + s.profileName()
	}
	return "", ""
}

// choice resolves FIPS and dual-stack endpoint flags and their configuration sources.
func (s *session) choice() (Choice, error) {
	var c Choice
	var err error
	if c.FIPS, c.FIPSFrom, err = s.flag(s.opts.FIPS, "AWS_USE_FIPS_ENDPOINT", "use_fips_endpoint"); err != nil {
		return Choice{}, err
	}
	if c.DualStack, c.DualStackFrom, err = s.flag(s.opts.DualStack, "AWS_USE_DUALSTACK_ENDPOINT", "use_dualstack_endpoint"); err != nil {
		return Choice{}, err
	}
	return c, nil
}

// flag resolves a single boolean endpoint option from caller override, env var, or AWS profile key.
func (s *session) flag(own *bool, variable, key string) (bool, string, error) {
	if own != nil {
		return *own, s.opts.Switch, nil
	}
	if v, ok := s.opts.Lookup(variable); ok && strings.TrimSpace(v) != "" {
		on, err := Flag(variable, v)
		return on, variable, err
	}
	p, err := s.profile(s.profileName())
	if err != nil {
		return false, "", nil
	}
	if v := strings.TrimSpace(p[key]); v != "" {
		where := key + " in AWS profile " + s.profileName()
		on, err := Flag(where, v)
		return on, where, err
	}
	return false, "", nil
}

// locate returns the service's address in the region under the session's settings: the service's configured endpoint, otherwise the AWS
// host for the requested FIPS and dual-stack variant. It returns an error when a switch is invalid or AWS does not publish that host.
func (s *session) locate(service Service, region string) (Endpoint, error) {
	choice, err := s.choice()
	if err != nil {
		return Endpoint{}, err
	}
	configured, from := "", ""
	if service.ID != "" {
		configured, from = s.endpoint(service.ID)
	}
	return Resolve(service, region, choice, configured, from)
}

// Choice returns the resolved FIPS and dual-stack options and their configuration sources.
func (c *Chain) Choice() (Choice, error) {
	return c.s.choice()
}

// Endpoint returns the service's address in the region under the chain's settings. A configured endpoint takes precedence over FIPS and
// dual-stack, following AWS's order. It returns an error when a switch is invalid or AWS does not publish the requested host.
func (c *Chain) Endpoint(service Service, region string) (Endpoint, error) {
	return c.s.locate(service, region)
}

// files holds parsed AWS config, credentials, merged profiles, SSO sessions, and service overrides.
type files struct {
	profiles, credentials, merged, sso map[string]map[string]string
	services                           map[string]map[string]map[string]string
}

// expand expands environment variables and a leading ~ in path.
func expand(path string, getenv func(string) string) string {
	return fsx.ExpandFrom(os.Expand(path, getenv), getenv)
}

// file resolves override or falls back to ~/.aws/<name>.
func file(override, name string, getenv func(string) string) string {
	if override != "" {
		return expand(override, getenv)
	}
	return fsx.ExpandFrom(filepath.Join("~", ".aws", name), getenv)
}

// load parses the shared AWS config and credentials files, treating missing files as empty.
func load(configOverride, credentialsOverride string, getenv func(string) string) (*files, error) {
	out := &files{profiles: map[string]map[string]string{}, credentials: map[string]map[string]string{}, merged: map[string]map[string]string{},
		sso: map[string]map[string]string{}, services: map[string]map[string]map[string]string{}}
	config, err := readINI(file(configOverride, "config", getenv))
	if err != nil {
		return nil, err
	}
	for _, name := range config.order {
		values := config.flat[name]
		words, _ := strs.Shell(name)
		switch {
		case strings.HasPrefix(name, "profile") && len(words) == 2:
			out.profiles[words[1]] = values
		case strings.HasPrefix(name, "sso-session") && len(words) == 2:
			out.sso[words[1]] = values
		case strings.HasPrefix(name, "services") && len(words) == 2:
			out.services[words[1]] = config.nested[name]
		case name == "default":
			out.profiles["default"] = values
		}
	}
	creds, err := readINI(file(credentialsOverride, "credentials", getenv))
	if err != nil {
		return nil, err
	}
	for _, name := range creds.order {
		out.credentials[name] = creds.flat[name]
	}
	for name, p := range out.profiles {
		out.merged[name] = clone(p)
	}
	for name, p := range out.credentials {
		merged, ok := out.merged[name]
		if !ok {
			merged = map[string]string{}
			out.merged[name] = merged
		}
		for k, v := range p {
			merged[k] = v
		}
	}
	return out, nil
}

func clone(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ini represents a parsed INI file with section order, flat options, and one-level nested blocks.
type ini struct {
	order  []string
	flat   map[string]map[string]string
	nested map[string]map[string]map[string]string
}

func readINI(path string) (*ini, error) {
	empty := &ini{flat: map[string]map[string]string{}, nested: map[string]map[string]map[string]string{}}
	if path == "" {
		return empty, nil
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return empty, nil
	}
	data, err := os.ReadFile(path)
	if err == nil {
		var doc *ini
		if doc, err = parseINI(string(data)); err == nil {
			return doc, nil
		}
	}
	return nil, &Error{Message: fmt.Sprintf("Cannot read AWS config file %s.", path), Err: err}
}

// Sections parses INI text using Python configparser rules and returns lowercased option maps per section.
func Sections(text string) (map[string]map[string]string, error) {
	doc, err := parseINI(text)
	if err != nil {
		return nil, err
	}
	return doc.flat, nil
}

var option = lazyRegexp(`^(.*?)\s*([=:])\s*(.*)$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// parseINI parses INI text using Python configparser rules (no duplicates, DEFAULT inheritance, indented continuations).
func parseINI(text string) (*ini, error) {
	type section struct{ values map[string][]string }
	sections := map[string]*section{}
	var order []string
	defaults := &section{values: map[string][]string{}}
	var current *section
	key, indent := "", 0
	var bad []string
	assignment := option()
	for n, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		stripped := strings.TrimSpace(line)
		if strings.HasPrefix(stripped, "#") || strings.HasPrefix(stripped, ";") {
			continue
		}
		if stripped == "" {
			if current != nil && key != "" {
				current.values[key] = append(current.values[key], "")
			}
			continue
		}
		lead := len(line) - len(strings.TrimLeft(line, " \t"))
		if current != nil && key != "" && lead > indent {
			current.values[key] = append(current.values[key], stripped)
			continue
		}
		indent = lead
		if strings.HasPrefix(stripped, "[") {
			if end := strings.LastIndex(stripped, "]"); end > 1 {
				name := stripped[1:end]
				key = ""
				if name == "DEFAULT" {
					current = defaults
					continue
				}
				if _, dup := sections[name]; dup {
					return nil, fmt.Errorf("Your AWS config file has the section %q twice. Remove one of them.", name)
				}
				current = &section{values: map[string][]string{}}
				sections[name] = current
				order = append(order, name)
				continue
			}
		}
		if current == nil {
			return nil, fmt.Errorf("Line %d of your AWS config file comes before any section: %q. Put it under a section such as [default].", n+1, line)
		}
		m := assignment.FindStringSubmatch(stripped)
		if m == nil || strings.TrimSpace(m[1]) == "" {
			bad = append(bad, fmt.Sprintf("[line %2d]: %q", n+1, line))
			key = ""
			continue
		}
		name := strings.ToLower(strings.TrimRight(m[1], " \t"))
		if _, dup := current.values[name]; dup {
			return nil, fmt.Errorf("A section of your AWS config file sets %q twice. Remove one of them.", name)
		}
		current.values[name] = []string{strings.TrimSpace(m[3])}
		key = name
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("Your AWS config file has lines that can't be read: %s.", strings.Join(bad, " "))
	}
	doc := &ini{order: order, flat: map[string]map[string]string{}, nested: map[string]map[string]map[string]string{}}
	for _, name := range order {
		merged := map[string][]string{}
		for k, v := range defaults.values {
			merged[k] = v
		}
		for k, v := range sections[name].values {
			merged[k] = v
		}
		flat, nested := map[string]string{}, map[string]map[string]string{}
		for k, v := range merged {
			value := strings.TrimRight(strings.Join(v, "\n"), " \t\n")
			if len(v) > 1 && v[0] == "" {
				sub := map[string]string{}
				for _, line := range strings.Split(value, "\n") {
					if line = strings.TrimSpace(line); line == "" {
						continue
					}
					k, v, ok := strings.Cut(line, "=")
					if !ok {
						return nil, fmt.Errorf("Nested line %q in your AWS config file is missing '='. Write it as name = value.", line)
					}
					sub[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
				nested[k] = sub
			}
			flat[k] = value
		}
		doc.flat[name], doc.nested[name] = flat, nested
	}
	return doc, nil
}

// split parses a credential_process command string using Windows CRT or POSIX shell splitting rules.
func split(command string) ([]string, error) {
	if runtime.GOOS != "windows" {
		return strs.Shell(command)
	}
	var words []string
	var word strings.Builder
	quoted, slashes, started := false, 0, false
	flush := func() {
		word.WriteString(strings.Repeat(`\`, slashes))
		slashes = 0
	}
	for _, ch := range command {
		switch {
		case ch == '\\':
			slashes++
			started = true
		case ch == '"':
			word.WriteString(strings.Repeat(`\`, slashes/2))
			odd := slashes%2 == 1
			slashes, started = 0, true
			if odd {
				word.WriteRune('"')
				continue
			}
			quoted = !quoted
		case (ch == ' ' || ch == '\t') && !quoted:
			flush()
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			flush()
			word.WriteRune(ch)
			started = true
		}
	}
	if quoted {
		return nil, fmt.Errorf("Unclosed quote in AWS credential_process command: %s", command)
	}
	flush()
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

// parseTime parses common AWS credential expiration timestamp formats into UTC.
func parseTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if strings.HasSuffix(v, "UTC") {
		v = strings.TrimSuffix(v, "UTC") + "Z"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("Cannot parse timestamp %q in AWS credentials.", v)
}

// link represents one credential source in the AWS resolution chain.
type link struct {
	name string
	load func(ctx context.Context, s *session) (Provider, error)
}

// resolve walks the AWS credential chain in SDK order and returns the first matching provider and its source name.
func resolve(ctx context.Context, s *session) (Provider, string, error) {
	useEnv := s.opts.Profile == "" && s.opts.CredentialsFile == "" && s.opts.ConfigFile == ""
	profile := s.profileName()
	if _, err := s.profile(profile); err != nil {
		return nil, "", err
	}
	var links []link
	if useEnv {
		links = append(links, link{"env", func(ctx context.Context, s *session) (Provider, error) { return fromEnv(s) }})
	}
	links = append(links, link{"assume-role", func(ctx context.Context, s *session) (Provider, error) { return (&roles{s: s}).load(ctx, profile) }})
	links = append(links, profiled(profile, !useEnv)...)
	links = append(links,
		link{"container-role", func(ctx context.Context, s *session) (Provider, error) { return container(ctx, s) }},
		link{"iam-role", func(ctx context.Context, s *session) (Provider, error) { return instance(ctx, s) }})
	for _, l := range links {
		p, err := l.load(ctx, s)
		if err != nil {
			return nil, "", err
		}
		if p != nil {
			return p, l.name, nil
		}
	}
	return nil, "", ErrNoCredentials
}

// profiled returns the profile-scoped credential links after env and assume-role.
func profiled(profile string, noEnv bool) []link {
	return []link{
		{"assume-role-with-web-identity", func(ctx context.Context, s *session) (Provider, error) { return webIdentity(s, profile, noEnv) }},
		{"sso", func(ctx context.Context, s *session) (Provider, error) { return sso(s, profile) }},
		{"shared-credentials-file", func(ctx context.Context, s *session) (Provider, error) {
			f, err := s.shared()
			if err != nil {
				return nil, err
			}
			return section(f.credentials[profile], "shared-credentials-file")
		}},
		{"custom-process", func(ctx context.Context, s *session) (Provider, error) { return process(ctx, s, profile) }},
		{"config-file", func(ctx context.Context, s *session) (Provider, error) {
			f, err := s.shared()
			if err != nil {
				return nil, err
			}
			return section(f.profiles[profile], "config-file")
		}},
	}
}

// fromEnv loads AWS credentials from environment variables, requiring both access key ID and secret key.
func fromEnv(s *session) (Provider, error) {
	if s.env("AWS_ACCESS_KEY_ID") == "" {
		return nil, nil
	}
	read := func(context.Context) (Keys, error) {
		keys := Keys{AccessKeyID: s.env("AWS_ACCESS_KEY_ID"), SecretAccessKey: s.env("AWS_SECRET_ACCESS_KEY"), Source: "env"}
		if keys.AccessKeyID == "" {
			return Keys{}, &Error{Source: "env", Message: "AWS_SECRET_ACCESS_KEY is set without AWS_ACCESS_KEY_ID. Set both, or neither."}
		}
		if keys.SecretAccessKey == "" {
			return Keys{}, &Error{Source: "env", Message: "AWS_ACCESS_KEY_ID is set without AWS_SECRET_ACCESS_KEY. Set both, or neither."}
		}
		for _, name := range []string{"AWS_SECURITY_TOKEN", "AWS_SESSION_TOKEN"} {
			if v, ok := s.opts.Lookup(name); ok {
				keys.SessionToken = v
				break
			}
		}
		if expires := s.env("AWS_CREDENTIAL_EXPIRATION"); expires != "" {
			t, err := parseTime(expires)
			if err != nil {
				return Keys{}, &Error{Source: "env", Message: err.Error()}
			}
			keys.Expires = t
		}
		return keys, nil
	}
	keys, err := read(context.Background())
	if err != nil {
		return nil, err
	}
	if keys.Expires.IsZero() {
		return static{keys}, nil
	}
	return renewing(read, &keys), nil
}

// section reads static credentials from an INI profile map.
func section(values map[string]string, source string) (Provider, error) {
	key := values["aws_access_key_id"]
	if key == "" {
		return nil, nil
	}
	secret := values["aws_secret_access_key"]
	if secret == "" {
		return nil, &Error{Source: source, Message: "The AWS profile in " + source + " has aws_access_key_id without aws_secret_access_key. Set both."}
	}
	token := values["aws_session_token"]
	if token == "" {
		token = values["aws_security_token"]
	}
	return static{Keys{AccessKeyID: key, SecretAccessKey: secret, SessionToken: token, Source: source}}, nil
}

func pair(p map[string]string) bool {
	return p["aws_access_key_id"] != "" && p["aws_secret_access_key"] != ""
}

// process returns a credential provider backed by a profile's credential_process command.
func process(ctx context.Context, s *session, profile string) (Provider, error) {
	p, err := s.profile(profile)
	if err != nil {
		return nil, err
	}
	command := p["credential_process"]
	if command == "" {
		return nil, nil
	}
	fetch := func(ctx context.Context) (Keys, error) { return run(ctx, s, command) }
	keys, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	if keys.Expires.IsZero() {
		return static{keys}, nil
	}
	return renewing(fetch, &keys), nil
}

// run executes credential_process and parses its version 1 JSON credential output.
func run(ctx context.Context, s *session, command string) (Keys, error) {
	argv, err := split(command)
	if err != nil {
		return Keys{}, &Error{Source: "custom-process", Message: err.Error()}
	}
	if len(argv) == 0 {
		return Keys{}, &Error{Source: "custom-process", Message: "credential_process is set but empty in your AWS config."}
	}
	env := s.opts.Environ()
	cmd := exec.CommandContext(ctx, packages.Lookup(argv[0], env), argv[1:]...)
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if ctx.Err() != nil {
			return Keys{}, ctx.Err()
		}
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return Keys{}, &Error{Source: "custom-process", Message: stderr.String()}
		}
		return Keys{}, &Error{Source: "custom-process", Message: err.Error(), Err: err}
	}
	var raw map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return Keys{}, &Error{Source: "custom-process", Message: err.Error(), Err: err}
	}
	if version, ok := raw["Version"].(float64); !ok || version != 1 {
		gave := "no version"
		if v, ok := raw["Version"]; ok {
			gave = fmt.Sprintf("version %v", v)
		}
		return Keys{}, &Error{Source: "custom-process", Message: fmt.Sprintf("AWS credential_process returned %s; only version 1 is supported.", gave)}
	}
	for _, key := range []string{"AccessKeyId", "SecretAccessKey"} {
		if _, ok := raw[key]; !ok {
			return Keys{}, &Error{Source: "custom-process", Message: fmt.Sprintf("The AWS credential_process did not return %s.", key)}
		}
	}
	text := func(key string) string { v, _ := raw[key].(string); return v }
	keys := Keys{AccessKeyID: text("AccessKeyId"), SecretAccessKey: text("SecretAccessKey"), SessionToken: text("SessionToken"), Source: "custom-process"}
	if expires := text("Expiration"); expires != "" {
		t, err := parseTime(expires)
		if err != nil {
			return Keys{}, &Error{Source: "custom-process", Message: err.Error()}
		}
		keys.Expires = t
	}
	return keys, nil
}

// ---- STS ----

type stsKeys struct {
	AccessKeyID     string `xml:"AccessKeyId"`
	SecretAccessKey string `xml:"SecretAccessKey"`
	SessionToken    string `xml:"SessionToken"`
	Expiration      string `xml:"Expiration"`
}

// legacyGlobal lists regions served by the global STS endpoint when sts_regional_endpoints is legacy.
var legacyGlobal = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"ap-northeast-1": true, "ap-south-1": true, "ap-southeast-1": true, "ap-southeast-2": true, "aws-global": true,
		"ca-central-1": true, "eu-central-1": true, "eu-north-1": true, "eu-west-1": true, "eu-west-2": true, "eu-west-3": true, "sa-east-1": true,
		"us-east-1": true, "us-east-2": true, "us-west-1": true, "us-west-2": true}
})

// sts resolves the STS endpoint and signing region for the session.
func (s *session) sts() (Endpoint, error) {
	region := strings.TrimSpace(s.setting("AWS_DEFAULT_REGION", "region"))
	signing := region
	if signing == "" || signing == "aws-global" {
		signing = "us-east-1"
	}
	choice, err := s.choice()
	if err != nil {
		return Endpoint{}, err
	}
	if configured, from := s.endpoint(STS().ID); configured != "" {
		return Resolve(STS(), signing, choice, configured, from)
	}
	mode := strings.ToLower(strings.TrimSpace(s.setting("AWS_STS_REGIONAL_ENDPOINTS", "sts_regional_endpoints")))
	if !choice.FIPS && !choice.DualStack && (region == "" || region == "aws-global" || mode == "legacy" && legacyGlobal()[region]) {
		return Endpoint{Service: STS(), Region: signing, URL: "https://sts.amazonaws.com"}, nil
	}
	return Resolve(STS(), signing, choice, "", "")
}

// STS returns the resolved AWS STS endpoint and signing region for the chain.
func (c *Chain) STS() (Endpoint, error) {
	return c.s.sts()
}

// SSO resolves the AWS SSO portal and OIDC endpoints for the chain's profile.
func (c *Chain) SSO() (Endpoint, Endpoint, error) {
	s := c.s
	f, err := s.shared()
	if err != nil {
		return Endpoint{}, Endpoint{}, err
	}
	p := f.merged[s.profileName()]
	region := p["sso_region"]
	if name := p["sso_session"]; name != "" {
		region = cmp.Or(f.sso[name]["sso_region"], region)
	}
	if strings.TrimSpace(region) == "" {
		return Endpoint{}, Endpoint{}, &Error{Source: "sso", Message: fmt.Sprintf("AWS profile %s is missing sso_region.", s.profileName())}
	}
	portal, err := s.locate(SSO, region)
	if err != nil {
		return Endpoint{}, Endpoint{}, err
	}
	oidc, err := s.locate(SSOOIDC, region)
	return portal, oidc, err
}

// call executes a signed or unsigned STS form-POST action.
func (s *session) call(ctx context.Context, action string, params url.Values, signer *Keys) ([]byte, error) {
	at, err := s.sts()
	if err != nil {
		return nil, err
	}
	params.Set("Action", action)
	params.Set("Version", "2011-06-15")
	body := []byte(params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at.URL+"/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("User-Agent", "IcebathAgent")
	if signer != nil {
		if err := Sign(req, body, *signer, "sts", at.Region, time.Now()); err != nil {
			return nil, err
		}
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var refused struct {
			Error struct {
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			} `xml:"Error"`
		}
		xml.Unmarshal(data, &refused)
		return nil, &ServiceError{Operation: action, StatusCode: resp.StatusCode, Code: refused.Error.Code, Message: refused.Error.Message}
	}
	return data, nil
}

func fromSTS(c stsKeys, source string) (Keys, error) {
	keys := Keys{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken, Source: source}
	if c.Expiration != "" {
		t, err := parseTime(c.Expiration)
		if err != nil {
			return Keys{}, err
		}
		keys.Expires = t
	}
	if !keys.Valid() {
		return Keys{}, &Error{Source: source, Message: "AWS STS returned incomplete credentials."}
	}
	return keys, nil
}

func sessionName() string {
	return fmt.Sprintf("botocore-session-%d", time.Now().Unix())
}

// roles resolves AssumeRole profiles while detecting circular source_profile chains.
type roles struct {
	s       *session
	visited []string
}

func assumes(p map[string]string) bool {
	_, role := p["role_arn"]
	_, web := p["web_identity_token_file"]
	return role && !web
}

func (r *roles) load(ctx context.Context, profile string) (Provider, error) {
	f, err := r.s.shared()
	if err != nil {
		return nil, err
	}
	if !assumes(f.merged[profile]) {
		return nil, nil
	}
	r.visited = []string{profile}
	return r.assume(ctx, profile)
}

// assume builds a refreshing AssumeRole credential provider for profile.
func (r *roles) assume(ctx context.Context, profile string) (Provider, error) {
	f, _ := r.s.shared()
	p := f.merged[profile]
	sourceProfile, hasSource := p["source_profile"]
	credentialSource, hasCredential := p["credential_source"]
	switch {
	case hasSource && hasCredential:
		return nil, &Error{Message: fmt.Sprintf("AWS profile %q sets both source_profile and credential_source. Keep only one.", profile)}
	case !hasSource && !hasCredential:
		return nil, &Error{Source: "assume-role", Message: "AWS profile sets role_arn without source_profile or credential_source. Add one of them."}
	case hasCredential:
		switch strings.ToLower(credentialSource) {
		case "environment", "ec2instancemetadata", "ecscontainer":
		default:
			return nil, &Error{Message: fmt.Sprintf("AWS credential_source %q is not supported.", credentialSource)}
		}
	default:
		if err := r.check(profile, sourceProfile); err != nil {
			return nil, err
		}
	}
	var source Provider
	var err error
	if hasCredential {
		source, err = r.credentialSource(ctx, credentialSource, profile)
	} else {
		r.visited = append(r.visited, sourceProfile)
		source, err = r.from(ctx, sourceProfile)
	}
	if err != nil {
		return nil, err
	}
	params := url.Values{"RoleArn": {p["role_arn"]}}
	if v, ok := p["external_id"]; ok {
		params.Set("ExternalId", v)
	}
	serial, mfa := p["mfa_serial"]
	if mfa {
		params.Set("SerialNumber", serial)
	}
	if v, ok := p["duration_seconds"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			params.Set("DurationSeconds", strconv.Itoa(n))
		}
	}
	cache := cliCache(params, p["role_session_name"], r.s.env)
	calls := 0
	return renewing(func(ctx context.Context) (Keys, error) {
		// For MFA-protected roles, check the AWS CLI cache before prompting or failing.
		if mfa {
			if keys, ok := cliKeys(cache); ok {
				return keys, nil
			}
			if calls > 0 {
				return Keys{}, &Error{Message: "AWS credentials cannot be renewed without an MFA code. Run `aws sts get-caller-identity` " +
					"with this AWS profile again to prompt for the code and cache new role keys."}
			}
		}
		calls++
		keys, err := source.Retrieve(ctx)
		if err != nil {
			return Keys{}, err
		}
		q := url.Values{}
		for k, v := range params {
			q[k] = append([]string(nil), v...)
		}
		q.Set("RoleSessionName", cmp.Or(p["role_session_name"], sessionName()))
		if mfa {
			code, err := r.s.opts.MFA(ctx, fmt.Sprintf("MFA code for %s: ", serial))
			if err != nil {
				return Keys{}, err
			}
			q.Set("TokenCode", code)
		}
		data, err := r.s.call(ctx, "AssumeRole", q, &keys)
		if err != nil {
			return Keys{}, err
		}
		var out struct {
			Result struct{ Credentials stsKeys } `xml:"AssumeRoleResult"`
		}
		if err := xml.Unmarshal(data, &out); err != nil {
			return Keys{}, err
		}
		return fromSTS(out.Result.Credentials, "assume-role")
	}, nil), nil
}

// cliCache computes the botocore-compatible AWS CLI role cache file path for params and session.
func cliCache(params url.Values, session string, getenv func(string) string) string {
	args := map[string]string{}
	for key := range params {
		args[key] = pythonQuote(params.Get(key))
	}
	if n, err := strconv.Atoi(params.Get("DurationSeconds")); err == nil {
		args["DurationSeconds"] = strconv.Itoa(n)
	}
	if session != "" {
		args["RoleSessionName"] = pythonQuote(session)
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, key := range slices.Sorted(maps.Keys(args)) {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pythonQuote(key) + ": " + args[key])
	}
	b.WriteByte('}')
	sum := sha1.Sum([]byte(b.String()))
	return fsx.ExpandFrom(filepath.Join("~", ".aws", "cli", "cache", hex.EncodeToString(sum[:])+".json"), getenv)
}

// pythonQuote encodes text using Python json.dumps escaping rules (escaping non-ASCII as \uXXXX).
func pythonQuote(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		case r < ' ' || r > '~':
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// cliKeys loads cached AssumeRole credentials from the AWS CLI cache if valid and outside the mandatory renewal window.
func cliKeys(path string) (Keys, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Keys{}, false
	}
	var kept struct {
		Credentials struct {
			AccessKeyID     string `json:"AccessKeyId"`
			SecretAccessKey string `json:"SecretAccessKey"`
			SessionToken    string `json:"SessionToken"`
			Expiration      string `json:"Expiration"`
		} `json:"Credentials"`
	}
	if json.Unmarshal(data, &kept) != nil {
		return Keys{}, false
	}
	c := kept.Credentials
	expires, err := parseTime(c.Expiration)
	keys := Keys{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken, Expires: expires, Source: "assume-role"}
	if err != nil || !keys.Valid() || time.Until(expires) <= mandatory {
		return Keys{}, false
	}
	return keys, true
}

// check verifies that source exists and does not create a source_profile cycle.
func (r *roles) check(parent, source string) error {
	f, _ := r.s.shared()
	p, ok := f.merged[source]
	if !ok {
		return &Error{Message: fmt.Sprintf("AWS profile %q references missing source_profile %q.", parent, source)}
	}
	for _, seen := range r.visited {
		if seen == source && (source != parent || !pair(p)) {
			return &Error{Message: fmt.Sprintf("AWS profiles form a cycle: %s leads back to %s. Configure direct credentials on one of them.",
				strings.Join(r.visited, ", "), source)}
		}
	}
	return nil
}

// from resolves credentials for a source_profile, recursing into nested AssumeRole chains.
func (r *roles) from(ctx context.Context, profile string) (Provider, error) {
	f, _ := r.s.shared()
	p := f.merged[profile]
	if pair(p) || !assumes(p) {
		for _, l := range profiled(profile, true) {
			found, err := l.load(ctx, r.s)
			if err != nil {
				return nil, err
			}
			if found != nil {
				return found, nil
			}
		}
		return nil, &Error{Message: fmt.Sprintf("AWS source_profile %q has no credentials configured.", profile)}
	}
	return r.assume(ctx, profile)
}

func (r *roles) credentialSource(ctx context.Context, name, profile string) (Provider, error) {
	var found Provider
	var err error
	switch strings.ToLower(name) {
	case "environment":
		found, err = fromEnv(r.s)
	case "ec2instancemetadata":
		found, err = instance(ctx, r.s)
	case "ecscontainer":
		found, err = container(ctx, r.s)
	}
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, &Error{Source: name, Message: "credential_source for AWS profile " + profile + " returned no credentials."}
	}
	return found, nil
}

// webIdentity loads credentials via AssumeRoleWithWebIdentity using env vars or profile config.
func webIdentity(s *session, profile string, noEnv bool) (Provider, error) {
	p, err := s.profile(profile)
	if err != nil {
		return nil, err
	}
	get := func(key, variable string) string {
		if !noEnv {
			if v, ok := s.opts.Lookup(variable); ok {
				return v
			}
		}
		return p[key]
	}
	tokenFile := get("web_identity_token_file", "AWS_WEB_IDENTITY_TOKEN_FILE")
	if tokenFile == "" {
		return nil, nil
	}
	role := get("role_arn", "AWS_ROLE_ARN")
	if role == "" {
		return nil, &Error{Message: "AWS profile or environment configures web identity without a role. Set role_arn or AWS_ROLE_ARN."}
	}
	name := get("role_session_name", "AWS_ROLE_SESSION_NAME")
	return renewing(func(ctx context.Context) (Keys, error) {
		token, err := os.ReadFile(expand(tokenFile, s.env))
		if err != nil {
			return Keys{}, &Error{Source: "assume-role-with-web-identity", Message: err.Error(), Err: err}
		}
		data, err := s.call(ctx, "AssumeRoleWithWebIdentity", url.Values{"RoleArn": {role}, "RoleSessionName": {cmp.Or(name, sessionName())},
			"WebIdentityToken": {string(token)}}, nil)
		if err != nil {
			return Keys{}, err
		}
		var out struct {
			Result struct{ Credentials stsKeys } `xml:"AssumeRoleWithWebIdentityResult"`
		}
		if err := xml.Unmarshal(data, &out); err != nil {
			return Keys{}, err
		}
		return fromSTS(out.Result.Credentials, "assume-role-with-web-identity")
	}, nil), nil
}

// ---- SSO ----

var ssoRequired = []string{"sso_start_url", "sso_region", "sso_role_name", "sso_account_id"}

// LoginNeeded indicates that the AWS SSO login token is missing, expired, or rejected.
type LoginNeeded struct {
	Profile string
	Err     error
}

func (e *LoginNeeded) Error() string {
	return fmt.Sprintf("AWS SSO sign-in for profile %s has expired. Run `aws sso login --profile %s`.", e.Profile, e.Profile)
}

func (e *LoginNeeded) Unwrap() error { return e.Err }

// sso loads role credentials from an AWS SSO or sso-session profile.
func sso(s *session, profile string) (Provider, error) {
	f, err := s.shared()
	if err != nil {
		return nil, err
	}
	p := f.merged[profile]
	_, role := p["sso_role_name"]
	_, account := p["sso_account_id"]
	if !role && !account {
		return nil, nil
	}
	resolved := clone(p)
	required := ssoRequired
	if name, ok := p["sso_session"]; ok {
		session, ok := f.sso[name]
		if !ok {
			return nil, &Error{Message: fmt.Sprintf("Your AWS config does not define sso-session %q.", name)}
		}
		for k, v := range session {
			if prior, ok := resolved[k]; ok && prior != v {
				return nil, &Error{Message: fmt.Sprintf("AWS profile sets %s=%s, conflicting with sso-session value %s.", k, prior, v)}
			}
			resolved[k] = v
		}
		resolved["session_name"] = name
		required = append(required, "session_name")
	}
	var missing []string
	for _, k := range required {
		if _, ok := resolved[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, &Error{Message: fmt.Sprintf("AWS SSO profile %q is missing required keys: %s.", profile, strings.Join(missing, ", "))}
	}
	tokens := &ssoTokens{s: s, profile: profile, start: resolved["sso_start_url"], region: resolved["sso_region"], session: resolved["session_name"]}
	return renewing(func(ctx context.Context) (Keys, error) {
		token, err := tokens.token(ctx)
		if err != nil {
			return Keys{}, err
		}
		return s.roleKeys(ctx, profile, resolved["sso_region"], resolved["sso_account_id"], resolved["sso_role_name"], token)
	}, nil), nil
}

// ssoToken represents the JSON token payload cached by `aws sso login`.
type ssoToken struct {
	AccessToken           string `json:"accessToken"`
	ExpiresAt             string `json:"expiresAt"`
	RefreshToken          string `json:"refreshToken,omitempty"`
	ClientID              string `json:"clientId,omitempty"`
	ClientSecret          string `json:"clientSecret,omitempty"`
	RegistrationExpiresAt string `json:"registrationExpiresAt,omitempty"`
}

// cacheFile returns the ~/.aws/sso/cache path for the session name or legacy start URL.
func cacheFile(start, session string, getenv func(string) string) string {
	sum := sha1.Sum([]byte(cmp.Or(session, start)))
	return fsx.ExpandFrom(filepath.Join("~", ".aws", "sso", "cache", hex.EncodeToString(sum[:])+".json"), getenv)
}

// ssoTokens manages reading and refreshing cached AWS SSO access tokens.
type ssoTokens struct {
	s                               *session
	profile, start, region, session string
}

// ssoLockWait is the maximum time to wait for another process refreshing the same SSO cache file.
const ssoLockWait = 30 * time.Second

type viewingKey struct{}

// Viewing marks ctx as a read-only inspection so expiring SSO tokens are not refreshed during status checks.
func Viewing(ctx context.Context) context.Context {
	return context.WithValue(ctx, viewingKey{}, true)
}

func viewing(ctx context.Context) bool {
	looked, _ := ctx.Value(viewingKey{}).(bool)
	return looked
}

// read loads and validates the cached SSO token JSON file at path.
func (t *ssoTokens) read(path string) (ssoToken, map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ssoToken{}, nil, &Error{Message: fmt.Sprintf("No AWS SSO sign-in found for %s. Run `aws sso login`.", cmp.Or(t.session, t.start)),
			Err: &LoginNeeded{Profile: t.profile, Err: err}}
	}
	var raw map[string]any
	var tok ssoToken
	if err := json.Unmarshal(data, &raw); err != nil {
		return ssoToken{}, nil, &Error{Message: "Cannot read AWS SSO sign-in cache. Run `aws sso login`. " + err.Error(),
			Err: &LoginNeeded{Profile: t.profile, Err: err}}
	}
	json.Unmarshal(data, &tok)
	if tok.AccessToken == "" || tok.ExpiresAt == "" {
		return ssoToken{}, nil, &Error{Message: fmt.Sprintf("Incomplete AWS SSO sign-in cache for %s. Run `aws sso login`.", t.start),
			Err: &LoginNeeded{Profile: t.profile}}
	}
	return tok, raw, nil
}

func (t *ssoTokens) token(ctx context.Context) (string, error) {
	path := cacheFile(t.start, t.session, t.s.env)
	tok, _, err := t.read(path)
	if err != nil {
		return "", err
	}
	if t.session == "" {
		return tok.AccessToken, nil
	}
	expires, err := parseTime(tok.ExpiresAt)
	if err != nil {
		return "", &Error{Message: "Cannot parse AWS SSO sign-in expiry. Run `aws sso login`. " + err.Error(), Err: &LoginNeeded{Profile: t.profile, Err: err}}
	}
	if time.Until(expires) < advisory && !viewing(ctx) {
		if tok, err = t.renew(ctx, path, tok); err != nil {
			return "", err
		}
		expires, _ = parseTime(tok.ExpiresAt)
	}
	if !expires.After(time.Now()) {
		if viewing(ctx) && renewable(tok) {
			return "", &Error{Source: "sso", Message: "AWS SSO sign-in expired and will be renewed on the next AWS request."}
		}
		return "", &Error{Source: "sso", Message: "AWS SSO sign-in expired and could not be renewed. Run `aws sso login`.", Err: &LoginNeeded{Profile: t.profile}}
	}
	return tok.AccessToken, nil
}

// renew refreshes the cached SSO token under a file lock, returning any token refreshed concurrently by another process.
func (t *ssoTokens) renew(ctx context.Context, path string, read ssoToken) (ssoToken, error) {
	release, err := fsx.Lock(ctx, path+".lock", ssoLockWait)
	if err != nil {
		return read, nil
	}
	defer release()
	tok, raw, err := t.read(path)
	if err != nil {
		return ssoToken{}, err
	}
	if expires, err := parseTime(tok.ExpiresAt); err == nil && time.Until(expires) >= advisory {
		return tok, nil
	}
	fresh, ok, err := t.refresh(ctx, tok)
	if err != nil {
		return ssoToken{}, err
	}
	if !ok {
		return tok, nil
	}
	for k, v := range map[string]any{"startUrl": t.start, "region": t.region, "accessToken": fresh.AccessToken, "expiresAt": fresh.ExpiresAt,
		"clientId": tok.ClientID, "clientSecret": tok.ClientSecret, "registrationExpiresAt": tok.RegistrationExpiresAt} {
		raw[k] = v
	}
	if fresh.RefreshToken != "" {
		raw["refreshToken"] = fresh.RefreshToken
	}
	if encoded, err := json.Marshal(raw); err == nil {
		fsx.Write(path, encoded, 0o600)
	}
	fresh.ClientID, fresh.ClientSecret, fresh.RegistrationExpiresAt = tok.ClientID, tok.ClientSecret, tok.RegistrationExpiresAt
	if fresh.RefreshToken == "" {
		fresh.RefreshToken = tok.RefreshToken
	}
	return fresh, nil
}

// renewable reports whether tok has a refresh token and an active client registration.
func renewable(tok ssoToken) bool {
	if tok.RefreshToken == "" || tok.ClientID == "" || tok.ClientSecret == "" || tok.RegistrationExpiresAt == "" {
		return false
	}
	registered, err := parseTime(tok.RegistrationExpiresAt)
	return err == nil && registered.After(time.Now())
}

// refresh exchanges tok's refresh token at sso-oidc for a new access token.
func (t *ssoTokens) refresh(ctx context.Context, tok ssoToken) (ssoToken, bool, error) {
	if !renewable(tok) {
		return ssoToken{}, false, nil
	}
	at, err := t.s.locate(SSOOIDC, t.region)
	if err != nil {
		return ssoToken{}, false, &Error{Source: "sso", Message: err.Error(), Err: err}
	}
	body, _ := json.Marshal(map[string]string{"grantType": "refresh_token", "clientId": tok.ClientID, "clientSecret": tok.ClientSecret, "refreshToken": tok.RefreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at.URL+"/token", bytes.NewReader(body))
	if err != nil {
		return ssoToken{}, false, nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.s.http.Do(req)
	if err != nil {
		return ssoToken{}, false, nil
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken  string  `json:"accessToken"`
		ExpiresIn    float64 `json:"expiresIn"`
		RefreshToken string  `json:"refreshToken"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out.AccessToken == "" {
		return ssoToken{}, false, nil
	}
	return ssoToken{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken,
		ExpiresAt: time.Now().Add(time.Duration(out.ExpiresIn * float64(time.Second))).UTC().Format(time.RFC3339)}, true, nil
}

// roleKeys exchanges the SSO access token for temporary STS credentials for account and role.
func (s *session) roleKeys(ctx context.Context, profile, region, account, role, token string) (Keys, error) {
	at, err := s.locate(SSO, region)
	if err != nil {
		return Keys{}, &Error{Source: "sso", Message: err.Error(), Err: err}
	}
	q := url.Values{"account_id": {account}, "role_name": {role}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at.URL+"/federation/credentials?"+q.Encode(), nil)
	if err != nil {
		return Keys{}, err
	}
	req.Header.Set("x-amz-sso_bearer_token", token)
	resp, err := s.http.Do(req)
	if err != nil {
		return Keys{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return Keys{}, &Error{Source: "sso", Message: "AWS SSO sign-in for this profile has expired or been revoked. Run `aws sso login " +
			"--profile " + profile + "`.", Err: &LoginNeeded{Profile: profile}}
	}
	if resp.StatusCode != http.StatusOK {
		var refused struct {
			Message string `json:"message"`
		}
		json.Unmarshal(data, &refused)
		code, _, _ := strings.Cut(resp.Header.Get("x-amzn-ErrorType"), ":")
		return Keys{}, &ServiceError{Operation: "GetRoleCredentials", StatusCode: resp.StatusCode, Code: strings.TrimSpace(code), Message: refused.Message}
	}
	var out struct {
		Role struct {
			AccessKeyID     string `json:"accessKeyId"`
			SecretAccessKey string `json:"secretAccessKey"`
			SessionToken    string `json:"sessionToken"`
			Expiration      int64  `json:"expiration"`
		} `json:"roleCredentials"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Keys{}, err
	}
	return Keys{AccessKeyID: out.Role.AccessKeyID, SecretAccessKey: out.Role.SecretAccessKey, SessionToken: out.Role.SessionToken,
		Expires: time.UnixMilli(out.Role.Expiration).UTC(), Source: "sso"}, nil
}

// ---- container and instance roles ----

var containerHosts = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"169.254.170.2": true, "169.254.170.23": true, "fd00:ec2::23": true, "localhost": true}
})

// container loads credentials from the ECS or EKS container credential endpoint.
func container(ctx context.Context, s *session) (Provider, error) {
	if !s.has("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") && !s.has("AWS_CONTAINER_CREDENTIALS_FULL_URI") {
		return nil, nil
	}
	full := ""
	if relative, ok := s.opts.Lookup("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); ok {
		full = "http://169.254.170.2" + relative
	} else {
		full = s.env("AWS_CONTAINER_CREDENTIALS_FULL_URI")
		u, err := url.Parse(full)
		if err != nil {
			return nil, &Error{Source: "container-role", Message: err.Error(), Err: err}
		}
		h := u.Hostname()
		if ip := net.ParseIP(h); !(ip != nil && ip.IsLoopback()) && !containerHosts()[h] {
			return nil, &Error{Source: "container-role", Message: fmt.Sprintf("AWS container credentials must come from loopback or "+
				"169.254.170.2, 169.254.170.23, fd00:ec2::23, or localhost, not %s.", h)}
		}
	}
	fetch := func(ctx context.Context) (Keys, error) {
		headers := map[string]string{"Accept": "application/json"}
		token := ""
		if path, ok := s.opts.Lookup("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); ok {
			data, err := os.ReadFile(path)
			if err != nil {
				return Keys{}, &Error{Source: "container-role", Message: err.Error(), Err: err}
			}
			token = string(data)
		} else if v, ok := s.opts.Lookup("AWS_CONTAINER_AUTHORIZATION_TOKEN"); ok {
			token = v
		}
		if token != "" || s.has("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE") || s.has("AWS_CONTAINER_AUTHORIZATION_TOKEN") {
			if strings.ContainsAny(token, "\r\n") {
				return Keys{}, &Error{Source: "container-role", Message: "AWS container authorization token contains invalid newline characters."}
			}
			headers["Authorization"] = token
		}
		var last error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return Keys{}, ctx.Err()
				case <-time.After(time.Second):
				}
			}
			keys, err := containerOnce(ctx, s.http, full, headers)
			if err == nil {
				return keys, nil
			}
			last = err
		}
		return Keys{}, &Error{Source: "container-role", Message: last.Error(), Err: last}
	}
	keys, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	return renewing(fetch, &keys), nil
}

func containerOnce(ctx context.Context, client *http.Client, full string, headers map[string]string) (Keys, error) {
	capped, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(capped, http.MethodGet, full, nil)
	if err != nil {
		return Keys{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Keys{}, fmt.Errorf("Failed to read AWS credentials from container metadata service: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return Keys{}, fmt.Errorf("Container metadata service returned HTTP %d: %s", resp.StatusCode, string(data))
	}
	var out struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		Token           string `json:"Token"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Keys{}, errors.New("Container metadata service returned unreadable AWS credentials.")
	}
	keys := Keys{AccessKeyID: out.AccessKeyID, SecretAccessKey: out.SecretAccessKey, SessionToken: out.Token, Source: "container-role"}
	if out.Expiration != "" {
		t, err := parseTime(out.Expiration)
		if err != nil {
			return Keys{}, err
		}
		keys.Expires = t
	}
	return keys, nil
}

// imds holds EC2 Instance Metadata Service settings for the session.
type imds struct {
	endpoint   string
	timeout    time.Duration
	attempts   int
	off, v1Off bool
}

func (s *session) imds() imds {
	c := imds{endpoint: "http://169.254.169.254/", timeout: time.Second, attempts: 1}
	if v := s.setting("AWS_EC2_METADATA_SERVICE_ENDPOINT", "ec2_metadata_service_endpoint"); v != "" {
		c.endpoint = strings.TrimRight(v, "/") + "/"
	} else if strings.EqualFold(s.setting("AWS_EC2_METADATA_SERVICE_ENDPOINT_MODE", "ec2_metadata_service_endpoint_mode"), "ipv6") {
		c.endpoint = "http://[fd00:ec2::254]/"
	}
	if f, err := strconv.ParseFloat(s.setting("AWS_METADATA_SERVICE_TIMEOUT", "metadata_service_timeout"), 64); err == nil && f > 0 {
		c.timeout = time.Duration(f * float64(time.Second))
	}
	if n, err := strconv.Atoi(s.setting("AWS_METADATA_SERVICE_NUM_ATTEMPTS", "metadata_service_num_attempts")); err == nil && n > 0 {
		c.attempts = n
	}
	c.off = s.opts.NoIMDS || truthy(s.setting("AWS_EC2_METADATA_DISABLED", "ec2_metadata_disabled"))
	c.v1Off = truthy(s.setting("AWS_EC2_METADATA_V1_DISABLED", "ec2_metadata_v1_disabled"))
	return c
}

// instance loads IAM role credentials via IMDSv2 (with optional v1 fallback), or returns nil if disabled or unavailable.
func instance(ctx context.Context, s *session) (Provider, error) {
	cfg := s.imds()
	if cfg.off {
		return nil, nil
	}
	keys, ok := cfg.fetch(ctx, s.http)
	if !ok {
		return nil, nil
	}
	return renewing(func(ctx context.Context) (Keys, error) {
		keys, ok := cfg.fetch(ctx, s.http)
		if !ok {
			return Keys{}, &Error{Source: "iam-role", Message: "Instance metadata service did not return AWS credentials."}
		}
		return keys, nil
	}, &keys), nil
}

// token fetches an IMDSv2 session token, returning false without error on 403/404/405 so v1 fallback can proceed.
func (c imds) token(ctx context.Context, client *http.Client) (string, bool, error) {
	for i := 0; i < c.attempts; i++ {
		capped, cancel := context.WithTimeout(ctx, c.timeout)
		req, err := http.NewRequestWithContext(capped, http.MethodPut, c.endpoint+"latest/api/token", nil)
		if err != nil {
			cancel()
			return "", false, err
		}
		req.Header.Set("x-aws-ec2-metadata-token-ttl-seconds", "21600")
		req.Header.Set("User-Agent", "IcebathAgent")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
				return "", false, nil
			}
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		cancel()
		switch resp.StatusCode {
		case http.StatusOK:
			return string(data), true, nil
		case http.StatusNotFound, http.StatusForbidden, http.StatusMethodNotAllowed:
			return "", false, nil
		case http.StatusBadRequest:
			return "", false, errors.New("Instance metadata service rejected the AWS credentials request.")
		}
	}
	return "", false, nil
}

func (c imds) get(ctx context.Context, client *http.Client, path, token string, ok func(int, []byte) bool) ([]byte, bool) {
	for i := 0; i < c.attempts; i++ {
		capped, cancel := context.WithTimeout(ctx, c.timeout)
		req, err := http.NewRequestWithContext(capped, http.MethodGet, c.endpoint+path, nil)
		if err != nil {
			cancel()
			return nil, false
		}
		req.Header.Set("User-Agent", "IcebathAgent")
		if token != "" {
			req.Header.Set("x-aws-ec2-metadata-token", token)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		cancel()
		if ok(resp.StatusCode, data) {
			return data, true
		}
	}
	return nil, false
}

// fetch retrieves the IAM role name and credentials from IMDS, extending near-expiry TTLs to keep stale credentials usable briefly.
func (c imds) fetch(ctx context.Context, client *http.Client) (Keys, bool) {
	token, haveToken, err := c.token(ctx, client)
	if err != nil || !haveToken && c.v1Off {
		return Keys{}, false
	}
	const base = "latest/meta-data/iam/security-credentials/"
	roleData, ok := c.get(ctx, client, base, token, func(status int, data []byte) bool { return status == 200 && len(data) > 0 })
	if !ok {
		return Keys{}, false
	}
	data, ok := c.get(ctx, client, base+strings.TrimSpace(string(roleData)), token, func(status int, data []byte) bool {
		var probe map[string]any
		return status == 200 && len(data) > 0 && json.Unmarshal(data, &probe) == nil
	})
	if !ok {
		return Keys{}, false
	}
	var out map[string]any
	json.Unmarshal(data, &out)
	text := func(key string) string { v, _ := out[key].(string); return v }
	for _, key := range []string{"AccessKeyId", "SecretAccessKey", "Token", "Expiration"} {
		if _, has := out[key]; !has {
			return Keys{}, false
		}
	}
	keys := Keys{AccessKeyID: text("AccessKeyId"), SecretAccessKey: text("SecretAccessKey"), SessionToken: text("Token"), Source: "iam-role"}
	if expires, err := parseTime(text("Expiration")); err == nil {
		offset := 10*time.Minute + time.Duration(120+rand.IntN(481))*time.Second
		if now := time.Now().UTC(); !now.Before(expires.Add(-offset)) {
			expires = now.Add(offset)
		}
		keys.Expires = expires
	}
	return keys, true
}

// ---- probes ----

// NoMFA rejects MFA prompts during non-interactive request signing, directing users to cache credentials via AWS CLI.
func NoMFA(context.Context, string) (string, error) {
	return "", errors.New("This AWS profile requires an MFA code, which icebath cannot prompt for while signing requests. Run `aws sts " +
		"get-caller-identity` with this AWS profile to enter the code and cache the role keys, or choose an AWS profile " +
		"without mfa_serial.")
}

// Identity calls STS GetCallerIdentity at at and returns the caller ARN.
func Identity(ctx context.Context, env httpx.Env, keys Keys, at Endpoint) (string, error) {
	body := []byte("Action=GetCallerIdentity&Version=2011-06-15")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at.URL+"/", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	if err := Sign(req, body, keys, "sts", at.Region, time.Now()); err != nil {
		return "", err
	}
	resp, err := httpx.Client(env, 10*time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Failed to identify AWS credentials (HTTP status %d).", resp.StatusCode)
	}
	var parsed struct {
		Arn string `xml:"GetCallerIdentityResult>Arn"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	if parsed.Arn == "" {
		return "", errors.New("AWS GetCallerIdentity returned an empty ARN.")
	}
	return parsed.Arn, nil
}

// SharedProfiles returns sorted profile names from the shared AWS config and credentials files, or nil on error.
func SharedProfiles(getenv func(string) string) []string {
	shared, err := load(getenv("AWS_CONFIG_FILE"), getenv("AWS_SHARED_CREDENTIALS_FILE"), getenv)
	if err != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(shared.merged))
}

// ProfilesInFile reads an explicit AWS credentials file and returns the profile names defined in it.
func ProfilesInFile(path string, getenv func(string) string) ([]string, error) {
	ini, err := readINI(expand(path, getenv))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range ini.order {
		if strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	return names, nil
}
