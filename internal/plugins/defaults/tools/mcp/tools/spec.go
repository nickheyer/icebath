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
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// defaultKeepalive applies to remote servers without a keepalive setting.
const defaultKeepalive = 180 * time.Second

// Trust a server's settings may give it: full runs its tools as they are, untrusted asks before each tool that may write
const (
	TrustFull      = "full"
	TrustUntrusted = "untrusted"
)

// Settings of one server, its ${NAME} references rendered
type spec struct {
	Name string
	// Settings as kept, before rendering
	Raw map[string]any
	// Extension that ships it, empty for one the profile sets up
	Extension string

	Command   string
	Args      []string
	Env       map[string]string
	Cwd       string
	URL       string
	Headers   map[string]string
	Transport string
	Enabled   bool
	// Longest one tool call may run, the setting's when the server sets none
	Timeout        time.Duration
	ConnectTimeout time.Duration
	// Probe interval of the session, zero for none: remote servers and those that set one
	Keepalive   time.Duration
	Lazy        bool
	IdleTimeout time.Duration
	MaxLifetime time.Duration
	// Tools turned on: only those include names when it is set, otherwise all but those exclude names. Exact names or globs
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
	// References that rendered to nothing, by where they sit, and env names that were one such reference alone
	Missed map[string]bool
	Unset  map[string]bool
	// What each reference that rendered stood for, by the reference as written, which what is said of the server writes back as the reference
	resolved map[string]string
	// Settings as they read once every ${NAME} in them is put in
	rendered map[string]any
}

// Text with the value each reference in the server's settings stood for written back as the reference, the longest first: what a message
// or a log line of the server says, so none shows the value of a variable in place of the reference to it. A value of fewer than four
// characters is left, as it could be any word of the text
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
	// Model every request runs on, otherwise the first a request hints, and the provider of the profile it runs on, the helper task's when
	// empty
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

// Whether a server reaches over HTTP rather than a child process
func (s *spec) remote() bool { return s.URL != "" || s.Raw["url"] != nil }

func (s *spec) transportName() string {
	if !s.remote() {
		return "stdio"
	}
	return cmp.Or(s.Transport, "http")
}

var (
	truthy = map[string]bool{"true": true, "1": true, "yes": true, "on": true}
	falsy  = map[string]bool{"false": true, "0": true, "no": true, "off": true}
)

// Boolean of a setting, numbers by their value, words from a fixed set, the default otherwise, a setting that is none warned of as it is
// written, never as it reads once a ${NAME} in it is put in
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
		if truthy[word] {
			return true
		}
		if falsy[word] {
			return false
		}
	}
	log.Warn().Any("value", written).Bool("default", def).Msg("MCP setting expected true or false, using the default")
	return def
}

// Seconds of a setting, false when it is none or not a number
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

// Words a server's command is given: a line split as a shell splits it, or a list kept as it is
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

var reference = regexp.MustCompile(`\$\{([^}]+)\}`)

// Renders ${NAME} references of every text of a value: context names first, then the profile's environment, then the profile's MCP
// values. Missed references stay as written, recorded by where they sit
type renderer struct {
	config    *config.Config
	values    map[string]any
	workspace string
	missed    map[string]bool
	unset     map[string]bool
	// What each reference that rendered stood for, by the reference as written
	resolved map[string]string
	// Every text stays as it is written, such as those of a server a program lent a session with its values already in place
	literal bool
}

func newRenderer(cfg *config.Config, workspace string, extra map[string]string) *renderer {
	return renderWith(cfg, workspace, table(cfg.Get(mcpconfig.Values)), extra)
}

// Renderer of the values the profile keeps as given, read once for many servers, with the extra ones over them
func renderWith(cfg *config.Config, workspace string, given map[string]any, extra map[string]string) *renderer {
	values := maps.Clone(given)
	if values == nil {
		values = map[string]any{}
	}
	for k, v := range extra {
		values[k] = v
	}
	// Outside a session, the profile's own folder, never the one the server process started in
	if workspace == "" {
		workspace = cfg.ProfileDir(cfg.Profile())
	}
	return &renderer{config: cfg, values: values, workspace: workspace, missed: map[string]bool{}, unset: map[string]bool{},
		resolved: map[string]string{}}
}

// Value of a reference body, false when nothing gives it one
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
		out := reference.ReplaceAllStringFunc(x, func(raw string) string {
			if value, ok := r.lookup(raw[2 : len(raw)-1]); ok {
				r.resolved[raw] = value
				return value
			}
			missed++
			return raw
		})
		if missed > 0 {
			r.missed[path] = true
			if missed == 1 && reference.FindString(x) == x {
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

// Text of every ${NAME} of a value, rendered with the profile's values
func (r *renderer) text(s string) string {
	return r.render(s, "").(string)
}

// Env of a server: a list of NAME=value, or a table of names and values, each name as it is written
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
	}
	return env
}

// Typed settings of one server, rendered
func parseSpec(cfg *config.Config, name string, raw map[string]any, workspace string) *spec {
	return parseSpecWith(cfg, name, raw, workspace, nil)
}

// Typed settings of one server, rendered with values given over the profile's own, such as those an install is about to keep
func parseSpecWith(cfg *config.Config, name string, raw map[string]any, workspace string, extra map[string]string) *spec {
	return parsed(newRenderer(cfg, workspace, extra), name, raw)
}

// Typed settings of a server a program lent a session, whose texts are taken as they are written: the program put its own values in
// before it handed the server over, and none of the profile's are its to name
func parseLent(cfg *config.Config, name string, raw map[string]any, workspace string) *spec {
	r := newRenderer(cfg, workspace, nil)
	r.literal = true
	return parsed(r, name, raw)
}

// Typed settings of one server as the renderer reads its texts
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
	// Split as a shell splits the line first, so a value put in for ${NAME} stays one word
	s.Args = Args(raw["args"])
	for i, word := range s.Args {
		s.Args[i] = r.render(word, ".args").(string)
	}
	s.Env = envOf(rendered["env"])
	for path := range r.unset {
		if rest, ok := strings.CutPrefix(path, ".env"); ok {
			// A table keeps the name as it is written, a list keeps NAME=value: both point at the name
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
	// A user says the server's tools run commands or code the agent writes, so they go with the terminal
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

// unreached refuses a server when its command, arguments, address or headers hold a variable that is not set.
// The server would otherwise get the reference itself.
func (s *spec) unreached() error {
	for _, field := range []struct{ path, title string }{{".command", "Command"}, {".args", "Arguments"}, {".url", "Address"},
		{".headers", "Headers"}} {
		var names []string
		for path := range s.Missed {
			if path != field.path && !strings.HasPrefix(path, field.path+".") && !strings.HasPrefix(path, field.path+"[") {
				continue
			}
			for _, m := range reference.FindAllStringSubmatch(fmt.Sprint(lookupPath(s.Raw, path)), -1) {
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
			return fmt.Errorf("%s of the MCP server %s names %s, which %s not set. Set it, or change the server in /mcp.", field.title, s.Name,
				strs.And(names), verb)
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

// count returns the group's number under the key, by the declared field of group.key.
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

// span returns the group's length of time under the key, by the declared field of group.key.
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

// Identity header of a server, a static value or the profile's name, empty when it has none or the block is unusable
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

// Headers of a remote server with its identity header, unless a header of that name is set in any casing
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

// Names of the references a remote server's url or headers still carry, which it can't connect without
func (s *spec) unsetRemote() []string {
	var refs []string
	texts := []string{s.URL}
	for _, v := range s.Headers {
		texts = append(texts, v)
	}
	for _, text := range texts {
		for _, m := range reference.FindAllStringSubmatch(text, -1) {
			if !slices.Contains(refs, m[1]) {
				refs = append(refs, m[1])
			}
		}
	}
	slices.Sort(refs)
	return refs
}

// A remote server whose url or headers name a value the profile does not have
type unsetError struct {
	server string
	refs   []string
}

func (e *unsetError) Error() string {
	parts := make([]string, len(e.refs))
	for i, ref := range e.refs {
		parts[i] = "${" + ref + "}"
	}
	return fmt.Sprintf("The address or headers for the MCP server %s use %s, which has no value. Set it under Values on its page in /mcp.",
		e.server, strings.Join(parts, ", "))
}

// Whether the tool is turned on by the server's tool filter
func (s *spec) allows(tool string) bool {
	if s.Included {
		return matches(tool, s.Include)
	}
	return !matches(tool, s.Exclude)
}

// Whether a tool name is one of the names, or matches one of their globs, case sensitive
func matches(tool string, patterns []string) bool {
	for _, p := range patterns {
		if p == tool || strings.ContainsAny(p, "*?[") && glob(p).MatchString(tool) {
			return true
		}
	}
	return false
}

// Shell glob as a whole string pattern: * any run, ? any one, [...] and [!...] sets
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
			b.WriteString("[" + strings.ReplaceAll(set, `\`, `\\`) + "]")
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

// Values of a setting that hide whitespace before or after them, warned of once per server and place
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
