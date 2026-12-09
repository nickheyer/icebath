package provider

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// HeaderSource is a header that a provider kind sends from an environment variable or a provider setting, for example OpenAI-Project from
// OPENAI_PROJECT_ID
type HeaderSource struct {
	// Header is the header that carries the value. It is empty when the variable lists several headers, one Name: Value pair per line, like
	// ANTHROPIC_CUSTOM_HEADERS
	Header string
	// Variable is the environment variable that supplies the value. Setting is the provider setting read before the variable, and it is empty
	// when no setting supplies the header
	Variable, Setting string
	// Hosts lists the hosts that receive the variable's value, for example api.openai.com. When Hosts is empty, the value goes to every
	// provider address. A value from the provider's own setting goes with every request the provider sends, because the user chose that value
	Hosts []string
	// APIKeyOnly omits this header on OAuth routes and on addresses that OfficialCodex matches, even when the provider sets it.
	APIKeyOnly bool
}

// Added is a header or query parameter that a provider sends on top of the headers its kind sets, together with its source
type Added struct {
	Name, Value string
	// From identifies the source: the variable name, or the provider setting by its title
	From string
	// Managed reports that the administrator set the value, so no user setting replaces it
	Managed bool
}

// Additions lists the headers and query parameters that a provider adds to every request on top of its kind's own headers. Refused has a
// sentence for each header or parameter left out, and Unsent has a sentence for each variable that is set for the kind's own hosts and
// was not sent to this address
type Additions struct {
	Headers, Query  []Added
	Refused, Unsent []string
}

// Header returns the added headers as a map from name to value
func (a Additions) Header() map[string]string {
	out := make(map[string]string, len(a.Headers))
	for _, added := range a.Headers {
		out[added.Name] = added.Value
	}
	return out
}

// Values returns the added query parameters as url.Values
func (a Additions) Values() url.Values {
	out := url.Values{}
	for _, added := range a.Query {
		out.Set(added.Name, added.Value)
	}
	return out
}

// controlled lists the headers that icebath sets on every request and that no added header replaces: the body type, length and encoding,
// the host and connection headers, the API version, the response format icebath accepts, and the AWS signature headers
var controlled = map[string]bool{"content-type": true, "content-length": true, "content-encoding": true, "transfer-encoding": true,
	"accept-encoding": true, "host": true, "connection": true, "keep-alive": true, "upgrade": true, "te": true, "trailer": true, "expect": true,
	"accept": true, "anthropic-version": true, "x-amz-date": true, "x-amz-security-token": true, "x-amz-content-sha256": true}

// credentialHeaders lists the headers that carry a request's credential. An added header can fill these only when the request has no key
// from the provider account
var credentialHeaders = map[string]bool{"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true,
	"proxy-authorization": true}

// Betas is the Anthropic API header for beta features, which icebath and the user can both set. An added value joins the betas that icebath
// negotiates
const Betas = "anthropic-beta"

// KeyHeader is the header that carries a provider's API key, as the provider's Key header setting chooses it. Every form other than the
// ones below sends a bearer token
type KeyHeader string

const (
	// KeyBearer sends Authorization: Bearer and the key, the form of every kind that names no other
	KeyBearer KeyHeader = providerconfig.BearerHeader
	// KeyXAPIKey sends the key in x-api-key, with the anthropic-version header that form needs
	KeyXAPIKey KeyHeader = providerconfig.XAPIKeyHeader
	// KeyAPIKey sends the key in api-key
	KeyAPIKey KeyHeader = providerconfig.APIKeyHeader
	// KeyGoogAPIKey sends the key in x-goog-api-key
	KeyGoogAPIKey KeyHeader = providerconfig.GoogAPIKeyHeader
)

// AnthropicVersion is the Messages API version that the x-api-key form sends
const AnthropicVersion = "2023-06-01"

// keyCarriers maps each form to the header its key goes in
var keyCarriers = map[KeyHeader]string{KeyBearer: "Authorization", KeyXAPIKey: "X-Api-Key", KeyAPIKey: "Api-Key", KeyGoogAPIKey: "X-Goog-Api-Key"}

// Known reports whether the form is one of the forms a key can go in
func (h KeyHeader) Known() bool {
	_, ok := keyCarriers[h]
	return ok
}

// Headers returns the headers that carry the key in the form: the header with the key, and the anthropic-version header for the x-api-key
// form, which goes even without a key
func (h KeyHeader) Headers(key string) map[string]string {
	out := map[string]string{}
	if h == KeyXAPIKey {
		out["anthropic-version"] = AnthropicVersion
	}
	key = strings.TrimSpace(key)
	switch {
	case key == "":
	case h == KeyXAPIKey, h == KeyAPIKey, h == KeyGoogAPIKey:
		out[keyCarriers[h]] = key
	default:
		out[keyCarriers[KeyBearer]] = "Bearer " + key
	}
	return out
}

// Set puts the key on the request headers in the form, after taking out every header that carries a key in another form, so the request
// goes with one credential. A request without a key keeps its headers
func (h KeyHeader) Set(header http.Header, key string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	for _, name := range keyCarriers {
		header.Del(name)
	}
	for name, value := range h.Headers(key) {
		header.Set(name, value)
	}
}

// Controlled reports whether icebath leaves out an added header with the name: either icebath sets that header on every request, or the
// header carries a credential and keyed reports that the request has its own key
func Controlled(name string, keyed bool) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return controlled[lower] || keyed && credentialHeaders[lower]
}

// refusal returns a sentence that explains why an added header with the name is left out and that gives its source. It returns an empty
// string when the header is kept
func refusal(name, from string, keyed bool) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "anthropic-version":
		return name + " from " + from + " is left out because icebath sets the API version itself."
	case lower == "accept":
		return name + " from " + from + " is left out because icebath sets the response format itself."
	case strings.HasPrefix(lower, "x-amz-"):
		return name + " from " + from + " is left out because it is part of icebath's AWS request signature."
	case controlled[lower]:
		return name + " from " + from + " is left out because icebath sets it from each request's body and connection."
	case keyed && credentialHeaders[lower]:
		return name + " from " + from + " is left out because it carries the provider account's key, which icebath sends itself in the " +
			"header the provider's Key header setting names. Change that setting to send the key in another header, or remove the account's " +
			"key if the provider should sign in with only this header."
	}
	return ""
}

// tokenByte reports whether c is an HTTP token character. Header names use only these characters
func tokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// malformed returns a sentence that explains why a header with the name and value can't be sent. The sentence uses where to describe the
// header and never repeats its value. It returns an empty string when the header can be sent. A value must not contain a control character
// other than tab, or a character above U+00FF, because a header can't carry those characters
func malformed(name, value, where string) string {
	if name == "" {
		return strings.ToUpper(where[:1]) + where[1:] + " has no header name before its colon."
	}
	for i := 0; i < len(name); i++ {
		if !tokenByte(name[i]) {
			return fmt.Sprintf("The name for %s has an invalid header name character at position %d.", where, i+1)
		}
	}
	for i, r := range []rune(value) {
		if r == '\r' || r == '\n' || r == 0 || r > 0xFF || r < 0x20 && r != '\t' || r == 0x7F {
			return fmt.Sprintf("The value for %s has a character that is not allowed in a header, such as a line break or a curly quote, at position %d.",
				where, i+1)
		}
	}
	return ""
}

// Lines parses a variable that lists headers one Name: Value pair per line, the way ANTHROPIC_CUSTOM_HEADERS is written. It splits each
// line at its first colon, trims both sides and skips blank lines. It returns an error for a line with no colon, no name, or a character
// that a header can't carry. The error identifies the line by its position and the variable, never by its value
func Lines(text, variable string) ([][2]string, error) {
	var out [][2]string
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	count := 0
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	n := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		n++
		where := fmt.Sprintf("header %d of %d in %s", n, count, variable)
		name, value, found := strings.Cut(line, ":")
		if !found {
			return nil, fmt.Errorf("Header %d of %d in %s has no colon. Write each header as Name: Value on a separate "+
				"line.", n, count, variable)
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if why := malformed(name, value, where); why != "" {
			return nil, fmt.Errorf("%s Correct %s.", why, variable)
		}
		out = append(out, [2]string{name, value})
	}
	return out, nil
}

// settingTitle returns the title from the kind's setting with the key, or the key itself when the kind has no setting with that key
func (s Spec) settingTitle(key string) string {
	for _, setting := range s.Settings {
		if setting.Key == key && setting.Title != "" {
			return setting.Title
		}
	}
	return key
}

// reaches reports whether the base address is one of the hosts or under one of them. Every address matches when hosts is empty
func reaches(hosts []string, base string) bool {
	return len(hosts) == 0 || slices.ContainsFunc(hosts, func(host string) bool { return httpx.BaseHostMatches(base, host) })
}

// sourced returns the headers that the kind's header sources give a provider with the settings, for requests to the base address. Each
// header comes from its provider setting, otherwise from its variable when the base address is one of the source's hosts. It also returns a
// sentence for each variable left unsent because the address is not one of those hosts, and an error in words for a header that can't be
// sent. It skips APIKeyOnly sources when oauth is true and on addresses that OfficialCodex matches
func (s Spec) sourced(settings config.View, base string, oauth bool) ([]Added, []string, error) {
	var out []Added
	var unsent []string
	skipAPIKeyOnly := oauth || OfficialCodex(base)
	for _, source := range s.HeaderSources {
		if source.APIKeyOnly && skipAPIKeyOnly {
			continue
		}
		value, from, managed := "", "", false
		if source.Setting != "" {
			if v := strings.TrimSpace(settings.GetString(source.Setting)); v != "" {
				value, from = v, "the provider's "+s.settingTitle(source.Setting)+" setting"
			}
		}
		if value == "" && source.Variable != "" {
			if v, ok := settings.LookupEnv(source.Variable); ok && strings.TrimSpace(v) != "" {
				if reaches(source.Hosts, base) {
					value, from, managed = v, source.Variable, settings.EnvOrigin(source.Variable) != ""
				} else {
					unsent = append(unsent, fmt.Sprintf("%s is not sent to %s, which is not %s. Set the provider's %s setting to send it there.",
						source.Variable, cmp.Or(httpx.BaseHost(base), base), strings.Join(source.Hosts, " or "), s.settingTitle(source.Setting)))
				}
			}
		}
		if value == "" {
			continue
		}
		if source.Header != "" {
			value = strings.TrimSpace(value)
			if why := malformed(source.Header, value, source.Header+" from "+from); why != "" {
				return nil, nil, fmt.Errorf("%s Correct %s.", why, from)
			}
			out = append(out, Added{Name: source.Header, Value: value, From: from, Managed: managed})
			continue
		}
		lines, err := Lines(value, from)
		if err != nil {
			return nil, nil, err
		}
		for _, line := range lines {
			out = append(out, Added{Name: line[0], Value: line[1], From: from, Managed: managed})
		}
	}
	return out, unsent, nil
}

// entries reads the provider table setting under key as names and values, sorted by name. When header is true, each entry must be a valid
// header, and otherwise each entry needs a name. It returns an error in words for a name or value that can't be sent. The error identifies
// the setting by title and the entry by name, never by value
func entries(settings config.View, key, title string, header bool) ([]Added, error) {
	values, _ := settings.Get(key).(map[string]any)
	var out []Added
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if values[name] == nil {
			continue
		}
		value := cast.ToString(values[name])
		if header {
			if why := malformed(strings.TrimSpace(name), value, "the header "+name+" in "+title); why != "" {
				return nil, fmt.Errorf("%s Correct it in /providers.", why)
			}
		} else if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("A parameter in %s has no name. Correct it in /providers.", title)
		}
		out = append(out, Added{Name: strings.TrimSpace(name), Value: value, From: title})
	}
	return out, nil
}

// Additional returns the headers and query parameters that a provider with the settings adds to every request to the base address. The
// headers are the kind's sourced headers, for example OpenAI-Project from OPENAI_PROJECT_ID for OpenAI's own host, then the provider's own
// Headers setting over them, then the headers the administrator set over everything. The query parameters come from the provider's Query
// parameters setting. Headers that icebath controls are left out, and so are headers that carry a credential when keyed reports that the
// request has its own key. Query parameters are left out when signed reports that AWS signs the request, because a parameter added after
// the signature breaks it. Refused has a sentence for each header or parameter left out. It returns an error in words for a header or
// parameter that can't be sent, and then no request goes out
func (s Spec) Additional(settings config.View, base string, keyed, signed bool) (Additions, error) {
	return s.additional(settings, base, keyed, signed, s.Auth == AuthOAuth || OfficialCodex(base))
}

// AdditionalForAuth returns the provider's additions like Additional, for a route that authenticates with auth.
func (s Spec) AdditionalForAuth(settings config.View, base string, auth AuthKind, keyed, signed bool) (Additions, error) {
	return s.additional(settings, base, keyed, signed, auth == AuthOAuth || s.Auth == AuthOAuth || OfficialCodex(base))
}

func (s Spec) additional(settings config.View, base string, keyed, signed, oauth bool) (Additions, error) {
	var out Additions
	sourced, unsent, err := s.sourced(settings, base, oauth)
	if err != nil {
		return out, err
	}
	out.Unsent = unsent
	own, err := entries(settings, providerconfig.ExtraHeaders, "the provider's Headers setting", true)
	if err != nil {
		return out, err
	}
	// Sourced headers first, the provider's own over them, and what the administrator set over both
	merged := map[string]Added{}
	var order []string
	put := func(added Added) {
		key := strings.ToLower(added.Name)
		if prior, ok := merged[key]; ok && prior.Managed && !added.Managed {
			out.Refused = append(out.Refused, added.Name+" from "+added.From+" is left out because your administrator sets it.")
			return
		}
		if _, ok := merged[key]; !ok {
			order = append(order, key)
		}
		merged[key] = added
	}
	for _, added := range slices.Concat(sourced, own) {
		if why := refusal(added.Name, added.From, keyed); why != "" {
			out.Refused = append(out.Refused, why)
			continue
		}
		put(added)
	}
	for _, key := range order {
		out.Headers = append(out.Headers, merged[key])
	}
	query, err := entries(settings, providerconfig.ExtraQuery, "the provider's Query parameters setting", false)
	if err != nil {
		return out, err
	}
	if signed && len(query) > 0 {
		out.Refused = append(out.Refused, "The provider's query parameters are left out because AWS signs each request, and a "+
			"parameter added after the signature would break it.")
		return out, nil
	}
	out.Query = query
	return out, nil
}

// QueryOf returns the query parameters from a provider's settings. It returns nil while any parameter has no name, and Additional then
// refuses the provider's routes with an error in words
func QueryOf(settings config.View) url.Values {
	query, err := entries(settings, providerconfig.ExtraQuery, "the provider's Query parameters setting", false)
	if err != nil {
		return nil
	}
	return Additions{Query: query}.Values()
}

// Queried returns the address with the query parameters added. Parameters already in the address stay, and a parameter with the same name
// takes the value from query. It returns the address unchanged when query is empty or the address does not parse
func Queried(address string, query url.Values) string {
	if len(query) == 0 {
		return address
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	values := parsed.Query()
	for name := range query {
		values.Set(name, query.Get(name))
	}
	parsed.RawQuery = values.Encode()
	return parsed.String()
}

// Shown returns the added header names in one line for the user, each with its source in parentheses. It returns an empty string when
// Headers is empty
func (a Additions) Shown() string {
	var parts []string
	for _, added := range a.Headers {
		parts = append(parts, cmp.Or(http.CanonicalHeaderKey(added.Name), added.Name)+" ("+added.From+")")
	}
	return strings.Join(parts, ", ")
}
