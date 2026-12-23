// Package hookroutes parses and validates static webhook route definitions from configuration.
package hookroutes

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

// NoAuth disables signature verification on loopback-only webhook routes.
const NoAuth = "INSECURE_NO_AUTH"

// namePattern matches valid webhook route names, compiled on first use.
var namePattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`) })

// Route represents a parsed and validated static webhook route from settings.
type Route struct {
	// Name is the normalized route name; Key is its configuration path.
	Name, Key string
	// Route configuration fields decoded from settings; Mirror (mirror_to_session) also adds each delivered message to the receiving
	// chat's conversation.
	Description, Kind, Secret, Scheme, Prompt, Deliver, CronJob, Script, Filters, CoalesceKey string
	Unsigned, DeliverOnly, Restricted, Enabled, ResourceData, Mirror                          bool
	Events, Skills, Toolsets, Resources, Changes, Writable                                    []string
	CoalesceWindow, CoalesceMaxWait                                                           float64
	// Shared reports whether Secret was inherited from the top-level shared webhook secret.
	Shared bool
	// Problems lists validation errors prefixed with their configuration key.
	Problems []string
}

// Parse decodes and validates webhook routes from table under key, falling back to shared when no route secret is provided.
// Routes for kinds that receive external posts (per posted) require a resolved secret unless unsigned or NoAuth.
func Parse(key string, table map[string]any, shared string, posted func(kind string) bool) []Route {
	names := make([]string, 0, len(table))
	for name := range table {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []Route
	seen := map[string]string{}
	for _, raw := range names {
		at := key + "." + raw
		r := Route{Name: strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), " ", "-"), Key: at, Enabled: true}
		fields, ok := table[raw].(map[string]any)
		switch {
		case !namePattern().MatchString(r.Name):
			r.Problems = append(r.Problems, fmt.Sprintf("%s: %q is not a valid webhook name. Use lowercase letters, digits, hyphens, and "+
				"underscores, starting with a letter or digit.", at, raw))
		case seen[r.Name] != "":
			r.Problems = append(r.Problems, fmt.Sprintf("%s: duplicate webhook name %q (already defined at %s).", at, r.Name, seen[r.Name]))
		}
		seen[r.Name] = cmpOr(seen[r.Name], at)
		if !ok {
			if table[raw] != nil {
				r.Problems = append(r.Problems, fmt.Sprintf("%s: route must be a mapping with fields such as prompt and deliver, not %s.", at,
					kindOf(table[raw])))
			}
			fields = map[string]any{}
		}
		read := reader{at: at, fields: fields, route: &r}
		r.Description, r.Kind, r.Prompt = read.text("description"), strings.ToLower(read.text("kind")), read.text("prompt")
		r.Deliver, r.CronJob, r.Script = read.text("deliver"), read.text("cron_job"), read.text("script")
		r.Filters, r.CoalesceKey = read.text("filters"), read.text("coalesce_key")
		r.Scheme = strings.ToLower(read.text("scheme"))
		r.Unsigned, r.DeliverOnly, r.Restricted = read.truth("unsigned", false), read.truth("deliver_only", false), read.truth("restricted", false)
		r.Enabled, r.ResourceData, r.Mirror = read.truth("enabled", true), read.truth("resource_data", false), read.truth("mirror_to_session", false)
		r.Events, r.Skills, r.Toolsets = read.list("events"), read.list("skills"), read.list("toolsets")
		r.Resources, r.Changes, r.Writable = read.list("resources"), read.list("changes"), read.list("writable")
		r.CoalesceWindow, r.CoalesceMaxWait = read.number("coalesce_window"), read.number("coalesce_max_wait")
		// Support nested coalesce block (key, window_seconds, max_wait_seconds).
		if block, ok := fields["coalesce"].(map[string]any); ok {
			nested := reader{at: at + ".coalesce", fields: block, route: &r}
			r.CoalesceKey = cmpOr(r.CoalesceKey, nested.text("key"))
			r.CoalesceWindow, r.CoalesceMaxWait = max(r.CoalesceWindow, nested.number("window_seconds")), max(r.CoalesceMaxWait,
				nested.number("max_wait_seconds"))
		} else if fields["coalesce"] != nil {
			read.wrong("coalesce", "a mapping of key, window_seconds, and max_wait_seconds", fields["coalesce"])
		}
		if r.Kind == "signed" {
			r.Kind = ""
		}
		secret := ""
		secretVal, secretSet := fields["secret"]
		given := secretSet && secretVal != nil
		switch v := secretVal.(type) {
		case nil:
		case string:
			secret = strings.TrimSpace(v)
			if secret == "" {
				r.Problems = append(r.Problems, fmt.Sprintf("%s.secret: secret is blank; set a value (ideally ${NAME}) or omit the field to "+
					"use the shared secret.", at))
			}
		default:
			read.wrong("secret", "a string", v)
		}
		if !given {
			secret, r.Shared = strings.TrimSpace(shared), true
		}
		switch {
		case secret == NoAuth:
			r.Unsigned = true
		case strings.Contains(secret, "${"):
			r.Problems = append(r.Problems, fmt.Sprintf("%s: secret at %s references unset variable %s and will be used literally. Set the "+
				"variable or configure a secret store.", at, secretKey(key, at, r.Shared), secret))
		case !r.Unsigned:
			r.Secret = secret
		}
		if posted(r.Kind) && !r.Unsigned && r.Shared && secret == "" {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: missing secret. Set %s.secret (ideally as a ${NAME} variable) or %s, or set "+
				"unsigned for local-only testing.", at, at, strings.TrimSuffix(key, ".routes")+".secret"))
		}
		if r.CoalesceKey != "" && (r.DeliverOnly || r.CronJob != "") {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: coalescing is only supported for agent routes, not deliver_only or cron_job "+
				"routes.", at))
		}
		if _, known := hooksig.Named(r.Scheme); !known {
			r.Problems = append(r.Problems, fmt.Sprintf("%s.scheme: unknown signature scheme %q; choose from %s.", at, r.Scheme,
				strings.Join(hooksig.Names(), ", ")))
		}
		if r.DeliverOnly && (r.Deliver == "" || r.Deliver == "local") {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: deliver_only requires a delivery target. Set %s.deliver to a target such as "+
				"telegram or github.", at, at))
		}
		if r.DeliverOnly && r.CronJob != "" {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: deliver_only and cron_job cannot both be enabled.", at))
		}
		if r.Filters != "" && !json.Valid([]byte(r.Filters)) {
			r.Problems = append(r.Problems, fmt.Sprintf("%s.filters: filters must be valid JSON.", at))
		}
		if r.CoalesceKey == "" && (r.CoalesceWindow > 0 || r.CoalesceMaxWait > 0) {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: coalesce timeouts require a grouping field in %s.coalesce_key (for example, "+
				"pull_request.number).", at, at))
		}
		out = append(out, r)
	}
	return out
}

// secretKey returns the configuration key where the route's secret was sourced.
func secretKey(key, at string, shared bool) string {
	if shared {
		return strings.TrimSuffix(key, ".routes") + ".secret"
	}
	return at + ".secret"
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// kindOf returns a human-readable type label for value in validation errors.
func kindOf(value any) string {
	switch value.(type) {
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case []any, []string:
		return "a list"
	case int, int64, float64, json.Number:
		return "a number"
	}
	return fmt.Sprintf("%T", value)
}

// reader decodes fields for one route and appends key-prefixed validation errors.
type reader struct {
	at     string
	fields map[string]any
	route  *Route
}

func (r reader) wrong(field, want string, value any) {
	r.route.Problems = append(r.route.Problems, fmt.Sprintf("%s.%s: expected %s, got %s.", r.at, field, want, kindOf(value)))
}

func (r reader) text(field string) string {
	switch v := r.fields[field].(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case int, int64, float64, bool, json.Number:
		return fmt.Sprint(v)
	default:
		r.wrong(field, "a string", v)
		return ""
	}
}

func (r reader) truth(field string, otherwise bool) bool {
	switch v := r.fields[field].(type) {
	case nil:
		return otherwise
	case bool:
		return v
	case string:
		if on, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return on
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "yes", "on":
			return true
		case "no", "off":
			return false
		}
		r.wrong(field, "true or false", v)
	default:
		r.wrong(field, "true or false", v)
	}
	return otherwise
}

func (r reader) list(field string) []string {
	var out []string
	add := func(text string) {
		if text = strings.TrimSpace(text); text != "" && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	switch v := r.fields[field].(type) {
	case nil:
	case string:
		for _, part := range strings.Split(v, ",") {
			add(part)
		}
	case []string:
		for _, item := range v {
			add(item)
		}
	case []any:
		for _, item := range v {
			switch text := item.(type) {
			case string:
				add(text)
			case int, int64, float64, json.Number:
				add(fmt.Sprint(text))
			default:
				r.wrong(field, "a list of strings", v)
				return out
			}
		}
	default:
		r.wrong(field, "a list of strings", v)
	}
	return out
}

func (r reader) number(field string) float64 {
	switch v := r.fields[field].(type) {
	case nil:
		return 0
	case int:
		return r.least(field, float64(v))
	case int64:
		return r.least(field, float64(v))
	case float64:
		return r.least(field, v)
	case json.Number:
		if n, err := v.Float64(); err == nil {
			return r.least(field, n)
		}
	case string:
		if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return r.least(field, n)
		}
	}
	r.wrong(field, "a number of seconds", r.fields[field])
	return 0
}

// maxDurationSeconds caps duration fields below int32 seconds so API conversion and time.Duration scaling never overflow.
const maxDurationSeconds = float64(math.MaxInt32)

// least validates that a duration in seconds is finite, non-negative, and below maxDurationSeconds.
func (r reader) least(field string, n float64) float64 {
	if math.IsNaN(n) || math.IsInf(n, 0) || n >= maxDurationSeconds {
		r.route.Problems = append(r.route.Problems, fmt.Sprintf("%s.%s: duration must be a finite number of seconds below 68 years.", r.at, field))
		return 0
	}
	if n < 0 {
		r.route.Problems = append(r.route.Problems, fmt.Sprintf("%s.%s: duration cannot be negative.", r.at, field))
		return 0
	}
	return n
}
