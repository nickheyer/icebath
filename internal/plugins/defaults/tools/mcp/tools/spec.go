package tools

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// defaultKeepalive applies to remote servers without a keepalive setting.
const defaultKeepalive = 180 * time.Second

// Trust levels for MCP servers: full skips per-call approval, while untrusted prompts before non-read-only tools.
const (
	TrustFull      = "full"
	TrustUntrusted = "untrusted"
)

// spec contains the parsed and variable-expanded configuration for one MCP server.
type spec struct {
	Name string
	// Raw configuration map prior to variable expansion.
	Raw map[string]any
	// Extension name for bundled servers, or empty for profile-configured servers.
	Extension string
	// Why a bundled server cannot run on this computer now and what to do, or empty when it can (mcp.Entry.Unavailable).
	Unavailable string

	Command   string
	Args      []string
	Env       map[string]string
	Cwd       string
	URL       string
	Headers   map[string]string
	Transport string
	Enabled   bool
	// Per-tool call timeout, or zero to use the shared default.
	Timeout        time.Duration
	ConnectTimeout time.Duration
	// Interactive OAuth wait budget for probes started by user sign-in, separate from network ConnectTimeout.
	LoginTimeout time.Duration
	// Session keepalive probe interval, or zero if disabled.
	Keepalive   time.Duration
	Lazy        bool
	IdleTimeout time.Duration
	MaxLifetime time.Duration
	// Tool filter lists (exact names or globs). Include takes precedence when set.
	Include, Exclude []string
	Included         bool
	Resources        bool
	Prompts          bool
	Trust            string
	Costs            *costPolicy
	CostErr          error
	Auth             string
	OAuth            mcp.OAuthConfig
	OAuthErr         error
	Sampling         samplingConfig
	Elicitation      elicitConfig
	Events           bool
	RunsCode         bool
	Protocol         string
	SkipPreflight    bool
	SSLVerify        any
	ClientCert       any
	ClientKey        any
	Passphrase       string
	Strict           bool
	Identity         [2]string
	Parallel         bool
	// Paths containing unresolved ${NAME} references, and env keys with completely unresolved values.
	Missed map[string]bool
	Unset  map[string]bool
	// Expanded values keyed by original ${NAME} reference, used to sanitize error/log messages.
	resolved map[string]string
	// Full configuration map after ${NAME} variable expansion.
	rendered map[string]any
}

// unrendered replaces expanded variable values (>= 4 chars) in text with their original ${NAME} references, longest values first.
func (s *spec) unrendered(text string) string {
	if s == nil || text == "" || len(s.resolved) == 0 {
		return text
	}
	type pair struct{ value, reference string }
	var pairs []pair
	for reference, value := range s.resolved {
		if len(value) >= 4 && strings.Contains(text, value) {
			pairs = append(pairs, pair{value, reference})
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int { return cmp.Or(len(b.value)-len(a.value), strings.Compare(a.value, b.value)) })
	var args []string
	for _, p := range pairs {
		args = append(args, p.value, p.reference)
	}
	if len(args) == 0 {
		return text
	}
	return strings.NewReplacer(args...).Replace(text)
}

type samplingConfig struct {
	Enabled bool
	// Override model (or empty to use request hints) and optional provider override.
	Model         string
	Provider      string
	Allowed       []string
	MaxRPM        int
	Timeout       time.Duration
	MaxTokens     int
	MaxToolRounds int
	Tools         bool
	LogLevel      zerolog.Level
}

type elicitConfig struct {
	Enabled bool
	Timeout time.Duration
}

// remote reports whether the server uses an HTTP/SSE URL rather than a local stdio process.
func (s *spec) remote() bool { return s.URL != "" || s.Raw["url"] != nil }

func (s *spec) transportName() string {
	if !s.remote() {
		return "stdio"
	}
	return cmp.Or(s.Transport, "http")
}

// truthy and falsy return the lowercase words boolish reads as true and as false.
var (
	truthy = sync.OnceValue(func() map[string]bool { return map[string]bool{"true": true, "1": true, "yes": true, "on": true} })
	falsy  = sync.OnceValue(func() map[string]bool { return map[string]bool{"false": true, "0": true, "no": true, "off": true} })
)

// boolish coerces boolean, numeric, and truthy/falsy string settings, falling back to def and warning on raw input.
func boolish(v, written any, def bool) bool {
	switch b := v.(type) {
	case nil:
		return def
	case bool:
		return b
	case int, int64, float64:
		return cast.ToFloat64(b) != 0
	case string:
		word := strings.ToLower(strings.TrimSpace(b))
		if truthy()[word] {
			return true
		}
		if falsy()[word] {
			return false
		}
	}
	log.Warn().Any("value", written).Bool("default", def).Msg("MCP setting expected true or false, using the default")
	return def
}

// seconds converts a numeric setting to float64 seconds, returning false if nil, NaN, Inf, or non-numeric.
func seconds(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	f, err := cast.ToFloat64E(v)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func duration(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// Args parses command arguments from a shell-split string or string slice.
func Args(v any) []string {
	if line, ok := v.(string); ok {
		words, err := strs.Shell(line)
		if err != nil {
			return []string{line}
		}
		return words
	}
	return stringList(v)
}

func stringList(v any) []string {
	switch list := v.(type) {
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			out = append(out, fmt.Sprint(item))
		}
		return out
	case []string:
		return slices.Clone(list)
	case string:
		return []string{list}
	}
	return nil
}

func table(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// reference matches a ${NAME} placeholder and captures NAME.
var reference = lazyRegexp(`\$\{([^}]+)\}`)

// renderer expands ${NAME} placeholders using context paths, process environment, and profile MCP variables.
type renderer struct {
	config    *config.Config
	values    map[string]any
	workspace string
	missed    map[string]bool
	unset     map[string]bool
	// Expanded values indexed by raw ${NAME} placeholder.
	resolved map[string]string
	// Skip variable expansion for lent servers because caller values are already resolved.
	literal bool
}

func newRenderer(cfg *config.Config, workspace string, extra map[string]string) *renderer {
	return renderWith(cfg, workspace, table(cfg.Get(mcpconfig.Values)), extra)
}

// renderWith constructs a renderer using pre-loaded profile values plus optional overrides in extra.
func renderWith(cfg *config.Config, workspace string, given map[string]any, extra map[string]string) *renderer {
	values := maps.Clone(given)
	if values == nil {
		values = map[string]any{}
	}
	for k, v := range extra {
		values[k] = v
	}
	// Default workspace to the profile directory when outside a session.
	if workspace == "" {
		workspace = cfg.ProfileDir(cfg.Profile())
	}
	return &renderer{config: cfg, values: values, workspace: workspace, missed: map[string]bool{}, unset: map[string]bool{},
		resolved: map[string]string{}}
}

// lookup resolves a ${NAME} placeholder body against built-in context variables, environment, and profile values.
func (r *renderer) lookup(body string) (string, bool) {
	name := strings.TrimSpace(body)
	switch name {
	case "userHome":
		return fsx.ExpandHome("~"), true
	case "workspaceFolder":
		return r.workspace, true
	case "workspaceFolderBasename":
		return filepath.Base(r.workspace), true
	case "pathSeparator", "/":
		return string(os.PathSeparator), true
	}
	name = strings.TrimSpace(strings.TrimPrefix(name, "env:"))
	if v, ok := r.config.LookupEnv(name); ok && v != "" {
		return v, true
	}
	if v, ok := r.values[name]; ok && fmt.Sprint(v) != "" {
		return fmt.Sprint(v), true
	}
	return "", false
}

func (r *renderer) render(v any, path string) any {
	if r.literal {
		return v
	}
	switch x := v.(type) {
	case string:
		missed := 0
		out := reference().ReplaceAllStringFunc(x, func(raw string) string {
			if value, ok := r.lookup(raw[2 : len(raw)-1]); ok {
				r.resolved[raw] = value
				return value
			}
			missed++
			return raw
		})
		if missed > 0 {
			r.missed[path] = true
			if missed == 1 && reference().FindString(x) == x {
				r.unset[path] = true
			}
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = r.render(item, path+"."+k)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = r.render(item, path+"["+strconv.Itoa(i)+"]")
		}
		return out
	}
	return v
}

// text expands ${NAME} placeholders in s.
func (r *renderer) text(s string) string {
	return r.render(s, "").(string)
}

// envOf parses server environment variables from either a NAME=value list or a string map.
func envOf(v any) map[string]string {
	env := map[string]string{}
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if name, value, ok := strings.Cut(fmt.Sprint(item), "="); ok && strings.TrimSpace(name) != "" {
				env[strings.TrimSpace(name)] = value
			}
		}
	case map[string]any:
		for name, value := range x {
			env[name] = fmt.Sprint(value)
		}
	case map[string]string:
		maps.Copy(env, x)
	}
	return env
}

// parseSpec parses and expands a server configuration map.
func parseSpec(cfg *config.Config, name string, raw map[string]any, workspace string) *spec {
	return parseSpecWith(cfg, name, raw, workspace, nil)
}

// parseSpecWith parses a server configuration map with extra variable overrides taking precedence over profile values.
func parseSpecWith(cfg *config.Config, name string, raw map[string]any, workspace string, extra map[string]string) *spec {
	return parsed(newRenderer(cfg, workspace, extra), name, raw)
}

// parseLent parses a lent server configuration without expanding ${NAME} placeholders.
func parseLent(cfg *config.Config, name string, raw map[string]any, workspace string) *spec {
	r := newRenderer(cfg, workspace, nil)
	r.literal = true
	return parsed(r, name, raw)
}

// parsed constructs a typed spec from raw using renderer r.
func parsed(r *renderer, name string, raw map[string]any) *spec {
	cfg := r.config
	rendered := r.render(raw, "").(map[string]any)
	// toggle reads a server toggle at its dotted path and falls back to the declared field's default
	toggle := func(path string) bool {
		def, _ := mcpconfig.ServerField(path).Default.(bool)
		return boolish(lookupPath(rendered, path), lookupPath(raw, path), def)
	}
	s := &spec{Name: name, Raw: raw, Enabled: toggle(mcpconfig.Enabled), Missed: r.missed, Unset: map[string]bool{}, resolved: r.resolved,
		rendered: rendered}
	s.Command = strings.TrimSpace(fmt.Sprint(orNil(rendered["command"])))
	// Split shell args before variable expansion so expanded values containing spaces stay single arguments.
	s.Args = Args(raw["args"])
	for i, word := range s.Args {
		s.Args[i] = r.render(word, ".args").(string)
	}
	s.Env = envOf(rendered["env"])
	for path := range r.unset {
		if rest, ok := strings.CutPrefix(path, ".env"); ok {
			// Map entries use .env.<NAME>, and slice entries use .env[i] with NAME=value.
			if i := strings.Index(rest, "["); i == 0 {
				if at, err := strconv.Atoi(strings.Trim(rest, "[]")); err == nil {
					if list, ok := raw["env"].([]any); ok && at < len(list) {
						key, _, _ := strings.Cut(fmt.Sprint(list[at]), "=")
						s.Unset[strings.TrimSpace(key)] = true
					}
				}
			} else {
				s.Unset[strings.TrimPrefix(rest, ".")] = true
			}
		}
	}
	s.Cwd = fsx.ExpandHome(fmt.Sprint(orNil(rendered["cwd"])))
	if rendered["url"] != nil {
		s.URL = strings.TrimSpace(fmt.Sprint(rendered["url"]))
	}
	s.Headers = map[string]string{}
	for k, v := range table(rendered["headers"]) {
		s.Headers[k] = fmt.Sprint(v)
	}
	s.Transport = strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(rendered["transport"]))))
	if f, ok := seconds(rendered["timeout"]); ok && f > 0 {
		s.Timeout = duration(f)
	} else if rendered["timeout"] != nil {
		log.Warn().Str("server", name).Any("value", raw["timeout"]).Msg("MCP timeout must be a number of seconds, ignoring it")
	}
	s.ConnectTimeout = mcpconfig.ConnectWait
	if f, ok := seconds(rendered["connect_timeout"]); ok && f > 0 {
		s.ConnectTimeout = duration(f)
	}
	if f, ok := seconds(rendered["keepalive_interval"]); ok && f > 0 {
		s.Keepalive = max(mcpconfig.KeepaliveLeast, duration(f))
	} else if s.remote() {
		s.Keepalive = defaultKeepalive
	}
	s.Lazy = toggle("lazy")
	limit := func(key string) time.Duration {
		v := rendered[key]
		f, ok := seconds(v)
		if v != nil && (!ok || f < 0) {
			log.Warn().Str("server", name).Str("setting", key).Any("value", raw[key]).
				Msg("MCP lifecycle limit must be a positive number of seconds, ignoring it")
			return 0
		}
		return duration(f)
	}
	s.IdleTimeout, s.MaxLifetime = limit("idle_timeout_seconds"), limit("max_lifetime_seconds")
	filter := table(rendered["tools"])
	_, s.Included = filter["include"].([]any)
	if text, ok := filter["include"].(string); ok {
		s.Included, s.Include = true, []string{text}
	} else {
		s.Include = stringList(filter["include"])
	}
	s.Exclude = stringList(filter["exclude"])
	s.Resources, s.Prompts = toggle(mcpconfig.Filter+".resources"), toggle(mcpconfig.Filter+".prompts")
	s.Trust = TrustFull
	if v := rendered["trust"]; v != nil {
		switch word := strings.ToLower(strings.TrimSpace(fmt.Sprint(v))); word {
		case TrustFull, TrustUntrusted:
			s.Trust = word
		default:
			log.Warn().Str("server", name).Any("value", raw["trust"]).
				Msg("MCP trust value unknown, treating the server as untrusted (valid: full, untrusted)")
			s.Trust = TrustUntrusted
		}
	}
	s.Costs, s.CostErr = parseCosts(name, rendered)
	s.Auth = strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(rendered["auth"]))))
	s.OAuth, s.OAuthErr = mcp.ParseOAuthConfig(filled(table(rendered[mcpconfig.OAuth]), mcpconfig.OAuth))
	sampling := table(rendered[mcpconfig.Sampling])
	s.Sampling = samplingConfig{Enabled: toggle(mcpconfig.Sampling + ".enabled"), Model: fmt.Sprint(orNil(sampling["model"])),
		Provider: strings.TrimSpace(fmt.Sprint(orNil(sampling["provider"]))), Allowed: stringList(sampling["allowed_models"]),
		MaxRPM: count(sampling, mcpconfig.Sampling, "max_rpm"), Timeout: span(sampling, mcpconfig.Sampling, "timeout"),
		MaxTokens: count(sampling, mcpconfig.Sampling, "max_tokens_cap"), MaxToolRounds: count(sampling, mcpconfig.Sampling, "max_tool_rounds"),
		Tools: toggle(mcpconfig.Sampling + ".expose_client_tools"), LogLevel: logLevel(sampling["log_level"])}
	elicit := table(rendered[mcpconfig.Elicitation])
	s.Elicitation = elicitConfig{Enabled: toggle(mcpconfig.Elicitation + ".enabled"), Timeout: span(elicit, mcpconfig.Elicitation, "timeout")}
	s.Events = toggle("events")
	// Mark servers with tools that run commands or code so they follow terminal access rules.
	s.RunsCode = toggle("runs_code")
	s.Protocol = strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(rendered["protocol"]))))
	s.SkipPreflight = toggle("skip_preflight")
	s.SSLVerify = true
	if v, ok := rendered["ssl_verify"]; ok {
		s.SSLVerify = v
	}
	s.ClientCert, s.ClientKey = rendered["client_cert"], rendered["client_key"]
	s.Passphrase = fmt.Sprint(orNil(rendered["client_key_passphrase"]))
	s.Strict = toggle("strict_redirect_headers")
	s.Identity = identity(name, cfg, table(rendered["identity_header"]), rendered["identity_header"] != nil)
	s.Parallel = toggle("supports_parallel_tool_calls")
	return s
}

func orNil(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// unreached refuses a server when its command, arguments, address or headers contain an unset variable.
// The server would otherwise get the reference itself.
func (s *spec) unreached() error {
	for _, field := range []struct{ path, title string }{{".command", "Command"}, {".args", "Arguments"}, {".url", "Address"},
		{".headers", "Headers"}} {
		var names []string
		for path := range s.Missed {
			if path != field.path && !strings.HasPrefix(path, field.path+".") && !strings.HasPrefix(path, field.path+"[") {
				continue
			}
			for _, m := range reference().FindAllStringSubmatch(fmt.Sprint(lookupPath(s.Raw, path)), -1) {
				if _, set := s.resolved[m[0]]; !set && !slices.Contains(names, m[1]) {
					names = append(names, m[1])
				}
			}
		}
		if len(names) > 0 {
			slices.Sort(names)
			verb := "is"
			if len(names) > 1 {
				verb = "are"
			}
			return fmt.Errorf("%s for MCP server %s references %s, which %s not set. Set it with /mcp value <NAME> <value>, or change the "+
				"server's settings.", field.title, s.Name, strs.And(names), verb)
		}
	}
	return nil
}

// filled returns a copy of the group's values with each field that the entry omits set to its declared Default.
// A duration is stored as seconds, the same format that entries use for durations.
func filled(values map[string]any, group string) map[string]any {
	out := maps.Clone(values)
	if out == nil {
		out = map[string]any{}
	}
	for _, field := range mcpconfig.ServerFields() {
		key, ok := strings.CutPrefix(field.Key, group+".")
		if !ok || out[key] != nil {
			continue
		}
		if length, isLength := field.Default.(time.Duration); isLength {
			out[key] = length.Seconds()
			continue
		}
		out[key] = field.Default
	}
	return out
}

// count returns the group's integer setting under key using the declared field for group.key.
// A number left out, unreadable or below the field's Least takes its Default, like a setting.
func count(values map[string]any, group, key string) int {
	field := mcpconfig.ServerField(group + "." + key)
	def := cast.ToInt(field.Default)
	n, err := cast.ToIntE(values[key])
	if values[key] == nil || err != nil || field.Least != nil && float64(n) < *field.Least {
		return def
	}
	return n
}

// span returns the group's duration setting under key using the declared field for group.key.
// A length left out, unreadable or below the field's Min takes its Default, like a setting.
func span(values map[string]any, group, key string) time.Duration {
	field := mcpconfig.ServerField(group + "." + key)
	def, _ := field.Default.(time.Duration)
	length, ok := config.Length(values[key], time.Second)
	if values[key] == nil || !ok || field.Min != nil && length < *field.Min {
		return def
	}
	return length
}

func logLevel(v any) zerolog.Level {
	switch strings.ToLower(fmt.Sprint(orNil(v))) {
	case "debug":
		return zerolog.DebugLevel
	case "warning", "warn":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	}
	return zerolog.InfoLevel
}

// identity parses an optional identity_header block for static or profile-derived HTTP headers.
func identity(server string, cfg *config.Config, block map[string]any, present bool) [2]string {
	if !present {
		return [2]string{}
	}
	ignore := func(detail string) [2]string {
		log.Warn().Str("server", server).Msg("MCP identity_header " + detail + ", ignoring it")
		return [2]string{}
	}
	if block == nil {
		return ignore("must be a mapping with 'name' and 'value' or 'value_from'")
	}
	name := strings.TrimSpace(fmt.Sprint(orNil(block["name"])))
	if name == "" {
		return ignore("requires a non-empty 'name'")
	}
	switch from := strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(block["value_from"])))); from {
	case "profile":
		return [2]string{name, cfg.Profile()}
	case "", "static":
		value := fmt.Sprint(orNil(block["value"]))
		if strings.TrimSpace(value) == "" {
			return ignore("with value_from: static requires a non-empty 'value'")
		}
		return [2]string{name, value}
	default:
		return ignore("value_from must be 'static' or 'profile'")
	}
}

// headers returns HTTP headers merged with the identity header unless an identically named header is already configured.
func (s *spec) headers() map[string]string {
	out := maps.Clone(s.Headers)
	if s.Identity[0] == "" {
		return out
	}
	for k := range out {
		if strings.EqualFold(k, s.Identity[0]) {
			return out
		}
	}
	out[s.Identity[0]] = s.Identity[1]
	return out
}

// unsetRemote returns sorted unresolved ${NAME} variable names remaining in a remote server's URL or headers.
func (s *spec) unsetRemote() []string {
	var refs []string
	texts := []string{s.URL}
	for _, v := range s.Headers {
		texts = append(texts, v)
	}
	for _, text := range texts {
		for _, m := range reference().FindAllStringSubmatch(text, -1) {
			if !slices.Contains(refs, m[1]) {
				refs = append(refs, m[1])
			}
		}
	}
	slices.Sort(refs)
	return refs
}

// unsetError reports unresolved ${NAME} placeholders in a remote server's URL or headers.
type unsetError struct {
	server string
	refs   []string
}

func (e *unsetError) Error() string {
	parts := make([]string, len(e.refs))
	for i, ref := range e.refs {
		parts[i] = "${" + ref + "}"
	}
	return fmt.Sprintf("The URL or headers for MCP server %s reference %s, which are unset. Set each with /mcp value <NAME> <value>.",
		e.server, strings.Join(parts, ", "))
}

// allows reports whether tool is enabled by the server's include/exclude filter.
func (s *spec) allows(tool string) bool {
	if s.Included {
		return matches(tool, s.Include)
	}
	return !matches(tool, s.Exclude)
}

// matches reports whether tool matches any exact name or glob pattern (case-sensitive).
func matches(tool string, patterns []string) bool {
	for _, p := range patterns {
		if p == tool || strings.ContainsAny(p, "*?[") && glob(p).MatchString(tool) {
			return true
		}
	}
	return false
}

// glob compiles a shell-style glob pattern (*, ?, [...], [!...] classes).
func glob(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			set := pattern[i+1 : i+1+end]
			if strings.HasPrefix(set, "!") {
				set = "^" + set[1:]
			}
			b.WriteByte('[')
			b.WriteString(strings.ReplaceAll(set, `\`, `\\`))
			b.WriteByte(']')
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile("^" + regexp.QuoteMeta(pattern) + "$")
	}
	return re
}

// warnWhitespace logs a warning once per server setting path containing leading or trailing whitespace.
func (s *spec) warnWhitespace(seen map[string]bool) {
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case string:
			if x != strings.TrimSpace(x) && !seen[s.Name+path] {
				seen[s.Name+path] = true
				log.Warn().Str("server", s.Name).Str("setting", strings.TrimPrefix(path, ".")).
					Msg("MCP setting has hidden leading or trailing whitespace, which often breaks authentication or connections. Check " +
						"for stray spaces or newlines")
			}
		case map[string]any:
			for k, item := range x {
				walk(item, path+"."+k)
			}
		case []any:
			for i, item := range x {
				walk(item, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(s.Raw, "")
}
