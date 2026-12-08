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
)

// A header a kind's providers send from a variable or a setting of the provider, such as OpenAI-Project from OPENAI_PROJECT_ID
type HeaderSource struct {
	// Header it is sent as. Empty for a variable that holds headers, one Name: Value a line, as ANTHROPIC_CUSTOM_HEADERS does
	Header string
	// Variable it is read from, and the provider's setting read before it, empty for none
	Variable, Setting string
	// Hosts a value of the variable is sent to, such as api.openai.com, every host of the provider when empty. A value of the provider's
	// own setting goes wherever the provider sends, as the user said so
	Hosts []string
	// APIKeyOnly omits this header on OAuth routes and OpenAI's ChatGPT Codex backend, even when set on the provider.
	APIKeyOnly bool
}

// A header or a query parameter a provider's requests carry beyond its kind's own, with where it was read
type Added struct {
	Name, Value string
	// Where it was read: a variable, or a setting of the provider by its title
	From string
	// The administrator set it, so no setting of the user's replaces it
	Managed bool
}

// What a provider adds to every request beyond its kind's own: headers and query parameters, what was left out of them, and the variables
// set for the kind's own hosts that its address is not one of, each said in a sentence
type Additions struct {
	Headers, Query  []Added
	Refused, Unsent []string
}

// The headers of the additions by name
func (a Additions) Header() map[string]string {
	out := make(map[string]string, len(a.Headers))
	for _, added := range a.Headers {
		out[added.Name] = added.Value
	}
	return out
}

// The query parameters of the additions
func (a Additions) Values() url.Values {
	out := url.Values{}
	for _, added := range a.Query {
		out.Set(added.Name, added.Value)
	}
	return out
}

// Headers icebath sets itself on every request, which no added header replaces: the type, length and encoding of the body, its host and
// connection, the API version, the stream it accepts and AWS's signature
var controlled = map[string]bool{"content-type": true, "content-length": true, "content-encoding": true, "transfer-encoding": true,
	"accept-encoding": true, "host": true, "connection": true, "keep-alive": true, "upgrade": true, "te": true, "trailer": true, "expect": true,
	"accept": true, "anthropic-version": true, "x-amz-date": true, "x-amz-security-token": true, "x-amz-content-sha256": true}

// Headers that carry the credential of a request, which an added header fills only for a provider whose requests carry none of their own
var credentialHeaders = map[string]bool{"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true,
	"proxy-authorization": true}

// Header whose values icebath and a person both give, the betas of the Anthropic API: an added one joins those icebath negotiates
const Betas = "anthropic-beta"

// Whether an added header of the name is left out: one icebath controls on every request, or one carrying a credential when the request has
// one of its own
func Controlled(name string, keyed bool) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return controlled[lower] || keyed && credentialHeaders[lower]
}

// Why an added header of the name is left out, as a sentence naming where it came from. Empty for one that is kept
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
		return name + " from " + from + " is left out because it carries the provider account's key, which icebath sends itself. " +
			"Remove the account's key if the provider should sign in with only this header."
	}
	return ""
}

// Characters a header name may hold, those of an HTTP token
func tokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// Why a header of the name and value can't be sent, as a sentence naming it by where it is, without its value. Empty when it can. A value
// holds no line break, NUL or character above U+00FF, which a header can't carry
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

// Headers of a variable that holds them, one Name: Value a line, as ANTHROPIC_CUSTOM_HEADERS writes them: each line split at its first
// colon, both sides trimmed, blank lines skipped. An error naming the line by its place and the variable, never its value, for a line with
// no colon, no name, or a character a header can't carry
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

// Title of a setting of the kind by its key, the key for one it declares none of
func (s Spec) settingTitle(key string) string {
	for _, setting := range s.Settings {
		if setting.Key == key && setting.Title != "" {
			return setting.Title
		}
	}
	return key
}

// Whether the base address is one of the hosts, or under one of them. Every address when there are none
func reaches(hosts []string, base string) bool {
	return len(hosts) == 0 || slices.ContainsFunc(hosts, func(host string) bool { return BaseHostMatches(base, host) })
}

// Headers the sources give a provider with the settings, whose requests go to the base address: each from the provider's setting, otherwise
// from its variable where the base address is one of its hosts, and the variables left unsent for an address that is not, in sentences;
// an error in words for one that can't be sent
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
						source.Variable, cmp.Or(BaseHost(base), base), strings.Join(source.Hosts, " or "), s.settingTitle(source.Setting)))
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

// A table of names and values of a provider's setting, read in the order of its names. An error in words for a name or value that can't
// be sent, which names the setting and the entry, never the value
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

// What a provider of the kind with the settings adds to every request to the base address: the kind's sourced headers, such as
// OpenAI-Project from OPENAI_PROJECT_ID for OpenAI's own host, then the provider's own Headers over them, those the administrator set over
// everything; and the provider's Query parameters. Headers icebath controls are left out, and those carrying a credential when the request
// has one of its own (keyed). Query parameters are left out of requests AWS signs (signed), as one added after the signature breaks it.
// Each left out is said in a sentence. An error in words for a header or parameter that can't be sent, which no request is sent with
func (s Spec) Additional(settings config.View, base string, keyed, signed bool) (Additions, error) {
	return s.additional(settings, base, keyed, signed, s.Auth == AuthOAuth || OfficialCodex(base))
}

// AdditionalForAuth returns the provider's additions for a route whose credential uses auth.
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

// Query parameters of a provider's settings, none while one of them has no name, which refuses its routes in words
func QueryOf(settings config.View) url.Values {
	query, err := entries(settings, providerconfig.ExtraQuery, "the provider's Query parameters setting", false)
	if err != nil {
		return nil
	}
	return Additions{Query: query}.Values()
}

// The provider's Query parameters added to an address, those the address has kept, the provider's winning over one of the same name;
// the address as it is when there are none or it does not read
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

// Header names of the additions as a line a user reads, each with where it came from. Empty for none
func (a Additions) Shown() string {
	var parts []string
	for _, added := range a.Headers {
		parts = append(parts, cmp.Or(http.CanonicalHeaderKey(added.Name), added.Name)+" ("+added.From+")")
	}
	return strings.Join(parts, ", ")
}
