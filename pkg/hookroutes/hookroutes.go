// Routes of webhooks declared in the settings rather than made on a screen: the table of them read into routes, each with what does not
// read in it said in words that name its key, as alpha refuses a static route that does not read
package hookroutes

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

// The secret alpha spells a route that takes events with no signature with, which a listener of this computer alone takes
const NoAuth = "INSECURE_NO_AUTH"

// What a route's name may be, as a made webhook's
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// One route as the settings declare it
type Route struct {
	// Its name as webhooks take it, and the key of the settings it is declared at
	Name, Key string
	// What a webhook of the name has, as its fields write it
	Description, Kind, Secret, Scheme, Prompt, Deliver, CronJob, Script, Filters, CoalesceKey string
	Unsigned, DeliverOnly, Restricted, Enabled, ResourceData                                  bool
	Events, Skills, Toolsets, Resources, Changes, Writable                                    []string
	CoalesceWindow, CoalesceMaxWait                                                           float64
	// The secret came from the shared one, the route setting none of its own
	Shared bool
	// What does not read in it, each a sentence naming the key; none for a route that reads
	Problems []string
}

// The routes of the table under the key, in the order of their names: each field read by its kind, a text, a truth, a list of texts or a
// number, a list also taken as text split by commas as alpha's command line takes it; the secret its own, else the shared one, NoAuth as
// unsigned; a route of a kind whose events a person's service posts, as posted says, needs a secret unless it takes unsigned events. A
// reference to a variable the settings could not read, still written ${NAME}, is no secret. What does not read is said, the route kept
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
		case !namePattern.MatchString(r.Name):
			r.Problems = append(r.Problems, fmt.Sprintf("%s: %q can't be a webhook's name. Use lower case letters, digits, hyphens and "+
				"underscores, starting with a letter or a digit.", at, raw))
		case seen[r.Name] != "":
			r.Problems = append(r.Problems, fmt.Sprintf("%s: it names the same webhook as %s, %s.", at, seen[r.Name], r.Name))
		}
		seen[r.Name] = cmpOr(seen[r.Name], at)
		if !ok {
			if table[raw] != nil {
				r.Problems = append(r.Problems, fmt.Sprintf("%s: a route is a table of its fields, such as prompt and deliver, not %s.", at,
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
		r.Enabled, r.ResourceData = read.truth("enabled", true), read.truth("resource_data", false)
		r.Events, r.Skills, r.Toolsets = read.list("events"), read.list("skills"), read.list("toolsets")
		r.Resources, r.Changes, r.Writable = read.list("resources"), read.list("changes"), read.list("writable")
		r.CoalesceWindow, r.CoalesceMaxWait = read.number("coalesce_window"), read.number("coalesce_max_wait")
		// alpha's coalesce block, key, window_seconds and max_wait_seconds, taken where the route writes it so
		if block, ok := fields["coalesce"].(map[string]any); ok {
			nested := reader{at: at + ".coalesce", fields: block, route: &r}
			r.CoalesceKey = cmpOr(r.CoalesceKey, nested.text("key"))
			r.CoalesceWindow, r.CoalesceMaxWait = max(r.CoalesceWindow, nested.number("window_seconds")), max(r.CoalesceMaxWait,
				nested.number("max_wait_seconds"))
		} else if fields["coalesce"] != nil {
			read.wrong("coalesce", "a table of key, window_seconds and max_wait_seconds", fields["coalesce"])
		}
		if r.Kind == "signed" {
			r.Kind = ""
		}
		secret := ""
		switch v := fields["secret"].(type) {
		case nil:
		case string:
			secret = strings.TrimSpace(v)
			if secret == "" {
				r.Problems = append(r.Problems, fmt.Sprintf("%s.secret: it is blank. Write the secret, best as ${NAME} of a variable, or leave "+
					"the field out for the shared one.", at))
			}
		default:
			read.wrong("secret", "text", v)
		}
		if _, given := fields["secret"]; !given {
			secret, r.Shared = strings.TrimSpace(shared), true
		}
		switch {
		case secret == NoAuth:
			r.Unsigned = true
		case strings.Contains(secret, "${"):
			r.Problems = append(r.Problems, fmt.Sprintf("%s: the secret of %s names %s, which the profile does not set, so it reads as written. "+
				"Set the variable, or a secret store that gives it.", at, secretKey(key, at, r.Shared), secret))
		case !r.Unsigned:
			r.Secret = secret
		}
		if posted(r.Kind) && !r.Unsigned && r.Shared && secret == "" {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: it has no secret. Set %s.secret, best as ${NAME} of a variable, or the shared %s. "+
				"For a test from this computer alone, set unsigned.", at, at, strings.TrimSuffix(key, ".routes")+".secret"))
		}
		if r.CoalesceKey != "" && (r.DeliverOnly || r.CronJob != "") {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: it groups events and delivers them as they are or runs a scheduled job; grouping is "+
				"for routes whose events the agent runs.", at))
		}
		if _, known := hooksig.Named(r.Scheme); !known {
			r.Problems = append(r.Problems, fmt.Sprintf("%s.scheme: there is no scheme of signature %s. Pick %s.", at, r.Scheme,
				strings.Join(hooksig.Names(), ", ")))
		}
		if r.DeliverOnly && (r.Deliver == "" || r.Deliver == "local") {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: it delivers its message as it is, which needs a place to deliver to. Set %s.deliver "+
				"to a real place, such as telegram or github.", at, at))
		}
		if r.DeliverOnly && r.CronJob != "" {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: it either delivers its message as it is or runs a scheduled job, not both.", at))
		}
		if r.Filters != "" && !json.Valid([]byte(r.Filters)) {
			r.Problems = append(r.Problems, fmt.Sprintf("%s.filters: the filters are no JSON.", at))
		}
		if r.CoalesceKey == "" && (r.CoalesceWindow > 0 || r.CoalesceMaxWait > 0) {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: waits of a group need the field that names the thing, %s.coalesce_key, such as "+
				"pull_request.number.", at, at))
		}
		out = append(out, r)
	}
	return out
}

// The key the secret of the route is read at: its own, or the shared one where it set none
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

// What a value is, as a person reads it
func kindOf(value any) string {
	switch value.(type) {
	case string:
		return "text"
	case bool:
		return "a truth"
	case []any, []string:
		return "a list"
	case int, int64, float64, json.Number:
		return "a number"
	}
	return fmt.Sprintf("%T", value)
}

// Reads the fields of one route, each problem said with its key
type reader struct {
	at     string
	fields map[string]any
	route  *Route
}

func (r reader) wrong(field, want string, value any) {
	r.route.Problems = append(r.route.Problems, fmt.Sprintf("%s.%s: it is %s, and it takes %s.", r.at, field, kindOf(value), want))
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
		r.wrong(field, "text", v)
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
				r.wrong(field, "a list of texts", v)
				return out
			}
		}
	default:
		r.wrong(field, "a list of texts", v)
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

// A number of seconds, none less than zero
func (r reader) least(field string, n float64) float64 {
	if n < 0 {
		r.route.Problems = append(r.route.Problems, fmt.Sprintf("%s.%s: the wait can't be less than zero seconds.", r.at, field))
		return 0
	}
	return n
}
