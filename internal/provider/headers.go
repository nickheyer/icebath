package provider

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// HeaderSource maps an environment variable or provider setting to an HTTP header (for example, a project header from a project variable).
type HeaderSource struct {
	// Header is the target header name, or empty when the variable contains multiple Name: Value lines.
	Header string
	// Variable is the source environment variable, and Setting is an optional provider setting checked before Variable.
	Variable, Setting string
	// Hosts restricts the environment variable to matching hosts; empty allows all hosts. Provider setting values apply to all requests.
	Hosts []string
	// APIKeyOnly omits this header on OAuth routes and on addresses the kind declares as its sign-in backend, even when the provider sets it.
	APIKeyOnly bool
}

// Added describes an extra header or query parameter added to requests along with its source.
type Added struct {
	Name, Value string
	// From identifies the source (environment variable name or provider setting title).
	From string
	// Managed reports whether an administrator set the value so user settings cannot override it.
	Managed bool
}

// Additions holds extra headers and query parameters for a provider, plus messages explaining omitted entries and host-restricted variables.
type Additions struct {
	Headers, Query  []Added
	Refused, Unsent []string
}

// Header returns the added headers as a name-to-value map.
func (a Additions) Header() map[string]string {
	out := make(map[string]string, len(a.Headers))
	for _, added := range a.Headers {
		out[added.Name] = added.Value
	}
	return out
}

// Values returns the added query parameters as url.Values.
func (a Additions) Values() url.Values {
	out := url.Values{}
	for _, added := range a.Query {
		out.Set(added.Name, added.Value)
	}
	return out
}

// controlled lists transport-managed HTTP headers that custom headers cannot override.
var controlled = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"content-type": true, "content-length": true, "content-encoding": true, "transfer-encoding": true,
		"accept-encoding": true, "host": true, "connection": true, "keep-alive": true, "upgrade": true, "te": true, "trailer": true, "expect": true,
		"accept": true, "anthropic-version": true, "x-amz-date": true, "x-amz-security-token": true, "x-amz-content-sha256": true}
})

// credentialHeaders lists headers used for request authentication, which custom headers can set only without a provider account key.
var credentialHeaders = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true,
		"proxy-authorization": true}
})

// Betas is the Anthropic beta header name; custom values are merged with icebath-negotiated betas.
const Betas = "anthropic-beta"

// KeyHeader selects which HTTP header transmits a provider's API key. Any unrecognized value defaults to a bearer token.
type KeyHeader string

const (
	// KeyBearer sends Authorization: Bearer with the key (default).
	KeyBearer KeyHeader = providerconfig.BearerHeader
	// KeyXAPIKey sends the key in x-api-key along with anthropic-version.
	KeyXAPIKey KeyHeader = providerconfig.XAPIKeyHeader
	// KeyAPIKey sends the key in api-key.
	KeyAPIKey KeyHeader = providerconfig.APIKeyHeader
	// KeyGoogAPIKey sends the key in x-goog-api-key.
	KeyGoogAPIKey KeyHeader = providerconfig.GoogAPIKeyHeader
)

// AnthropicVersion is the Messages API version sent with x-api-key.
const AnthropicVersion = "2023-06-01"

// keyCarriers maps each KeyHeader variant to its HTTP header name.
var keyCarriers = sync.OnceValue(func() map[KeyHeader]string {
	return map[KeyHeader]string{KeyBearer: "Authorization", KeyXAPIKey: "X-Api-Key", KeyAPIKey: "Api-Key", KeyGoogAPIKey: "X-Goog-Api-Key"}
})

// Known reports whether h is a recognized KeyHeader.
func (h KeyHeader) Known() bool {
	_, ok := keyCarriers()[h]
	return ok
}

// Headers returns the authentication headers for key, including anthropic-version for KeyXAPIKey even when key is empty.
func (h KeyHeader) Headers(key string) map[string]string {
	out := map[string]string{}
	if h == KeyXAPIKey {
		out["anthropic-version"] = AnthropicVersion
	}
	key = strings.TrimSpace(key)
	switch {
	case key == "":
	case h == KeyXAPIKey, h == KeyAPIKey, h == KeyGoogAPIKey:
		out[keyCarriers()[h]] = key
	default:
		out[keyCarriers()[KeyBearer]] = "Bearer " + key
	}
	return out
}

// Set writes the key into header using h's format after removing any other credential headers. No-op when key is empty.
func (h KeyHeader) Set(header http.Header, key string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	for _, name := range keyCarriers() {
		header.Del(name)
	}
	for name, value := range h.Headers(key) {
		header.Set(name, value)
	}
}

// Controlled reports whether name is a transport-managed header or a credential header when the request already has an API key.
func Controlled(name string, keyed bool) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return controlled()[lower] || keyed && credentialHeaders()[lower]
}

// refusal returns an explanation when an added header is omitted, or empty if the header is allowed.
func refusal(name, from string, keyed bool) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "anthropic-version":
		return name + " from " + from + " is omitted because icebath sets the API version."
	case lower == "accept":
		return name + " from " + from + " is omitted because icebath sets the response format."
	case strings.HasPrefix(lower, "x-amz-"):
		return name + " from " + from + " is omitted because it is part of icebath's AWS request signature."
	case controlled()[lower]:
		return name + " from " + from + " is omitted because icebath sets it from the request body and connection."
	case keyed && credentialHeaders()[lower]:
		return name + " from " + from + " is omitted because it duplicates the provider account's key, which icebath sends in the " +
			"configured Key header. Change that setting to use another header, or remove the account's key to use only this header."
	}
	return ""
}

// tokenByte reports whether c is a valid HTTP header token character.
func tokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// malformed returns an error message if a header name or value contains invalid characters, without echoing the header value.
func malformed(name, value, where string) string {
	if name == "" {
		return strings.ToUpper(where[:1]) + where[1:] + " is missing a header name before the colon."
	}
	for i := 0; i < len(name); i++ {
		if !tokenByte(name[i]) {
			return fmt.Sprintf("Header name for %s has an invalid character at position %d.", where, i+1)
		}
	}
	for i, r := range []rune(value) {
		if r == '\r' || r == '\n' || r == 0 || r > 0xFF || r < 0x20 && r != '\t' || r == 0x7F {
			return fmt.Sprintf("Header value for %s has a disallowed character (such as a line break or curly quote) at position %d.",
				where, i+1)
		}
	}
	return ""
}

// Lines parses newline-separated "Name: Value" header entries, skipping blank lines and rejecting invalid syntax or characters without echoing values.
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
			return nil, fmt.Errorf("Header %d of %d in %s is missing a colon. Write each header as Name: Value on its own line.",
				n, count, variable)
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if why := malformed(name, value, where); why != "" {
			return nil, fmt.Errorf("%s Fix %s.", why, variable)
		}
		out = append(out, [2]string{name, value})
	}
	return out, nil
}

// settingTitle returns the display title for key in s.Settings, or key if not found.
func (s Spec) settingTitle(key string) string {
	for _, setting := range s.Settings {
		if setting.Key == key && setting.Title != "" {
			return setting.Title
		}
	}
	return key
}

// reaches reports whether base matches any host in hosts, or returns true when hosts is empty.
func reaches(hosts []string, base string) bool {
	return len(hosts) == 0 || slices.ContainsFunc(hosts, func(host string) bool { return httpx.BaseHostMatches(base, host) })
}

// sourced resolves headers from s.HeaderSources using provider settings and environment variables for base, skipping APIKeyOnly sources on
// OAuth routes and at the kind's sign-in backend.
func (s Spec) sourced(settings config.View, base string, oauth bool) ([]Added, []string, error) {
	var out []Added
	var unsent []string
	for _, source := range s.HeaderSources {
		if source.APIKeyOnly && oauth {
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
					unsent = append(unsent, fmt.Sprintf("%s is not sent to %s (not %s). Set the provider's %s setting to send it there.",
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
				return nil, nil, fmt.Errorf("%s Fix %s.", why, from)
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

// entries reads sorted header or query parameter entries from a provider table setting, validating names and values without echoing values.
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
				return nil, fmt.Errorf("%s Fix it in /providers.", why)
			}
		} else if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("A parameter in %s is missing a name. Fix it in /providers.", title)
		}
		out = append(out, Added{Name: strings.TrimSpace(name), Value: value, From: title})
	}
	return out, nil
}

// Additional resolves extra headers and query parameters for a provider request to base, omitting controlled, admin-overridden, or conflicting
// credential headers and omitting query parameters on signed AWS requests.
func (s Spec) Additional(settings config.View, base string, keyed, signed bool) (Additions, error) {
	return s.additional(settings, base, keyed, signed, s.Auth == AuthOAuth || s.signIn(base))
}

// AdditionalForAuth returns the provider's additions like Additional, for a route that authenticates with auth.
func (s Spec) AdditionalForAuth(settings config.View, base string, auth AuthKind, keyed, signed bool) (Additions, error) {
	return s.additional(settings, base, keyed, signed, auth == AuthOAuth || s.Auth == AuthOAuth || s.signIn(base))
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
	// Apply sourced headers, then provider overrides, while preserving admin-managed entries.
	merged := map[string]Added{}
	var order []string
	put := func(added Added) {
		key := strings.ToLower(added.Name)
		if prior, ok := merged[key]; ok && prior.Managed && !added.Managed {
			out.Refused = append(out.Refused, added.Name+" from "+added.From+" is omitted because an administrator set it.")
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
		out.Refused = append(out.Refused, "Provider query parameters are omitted because AWS signs each request and extra parameters would break the signature.")
		return out, nil
	}
	out.Query = query
	return out, nil
}

// QueryOf returns query parameters from a provider's settings, or nil if any parameter is unnamed.
func QueryOf(settings config.View) url.Values {
	query, err := entries(settings, providerconfig.ExtraQuery, "the provider's Query parameters setting", false)
	if err != nil {
		return nil
	}
	return Additions{Query: query}.Values()
}

// Queried merges query into address, overwriting existing parameters with the same name.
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

// Shown formats added header names and their sources for display, or empty when Headers is empty.
func (a Additions) Shown() string {
	var parts []string
	for _, added := range a.Headers {
		parts = append(parts, cmp.Or(http.CanonicalHeaderKey(added.Name), added.Name)+" ("+added.From+")")
	}
	return strings.Join(parts, ", ")
}
