package authority

import (
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Owner rules determine whether a stored owner stamp (a history-control binding subject or unrouted session user ID) belongs to a
// caller. icebath assumes one machine owner: sign-in stamps map to the host owner via OwnerRule, while local stamps must match the OS
// account owning this process.

// LoginPrefix starts a sign-in owner stamp: "auth:v1:" followed by the JSON array [provider, issuer, user].
const LoginPrefix = "auth:v1:"

// nativeProvider is the provider in a native grant stamp where the user component is an OS subject rather than a sign-in identity.
const nativeProvider = "local"

// ErrHostOwner reports that the OS returned no user identity for this process, so the host owner cannot be determined.
var ErrHostOwner = errors.New("icebath cannot determine which user account it runs as, so it cannot identify the host owner. " +
	"Start icebath from a signed-in user account.")

// Login stores the provider, issuer, and user parsed from a login subject.
type Login struct {
	Provider, Issuer, User string
}

// ParseLogin parses a login subject formatted as LoginPrefix followed by a JSON array of three strings.
func ParseLogin(subject string) (Login, bool) {
	text, found := strings.CutPrefix(subject, LoginPrefix)
	if !found {
		return Login{}, false
	}
	value, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return Login{}, false
	}
	parts, ok := value.([]any)
	if !ok || len(parts) != 3 {
		return Login{}, false
	}
	var texts [3]string
	for i, part := range parts {
		if texts[i], ok = part.(string); !ok {
			return Login{}, false
		}
	}
	return Login{Provider: texts[0], Issuer: texts[1], User: texts[2]}, true
}

// LoginLabel returns the trimmed "provider:user" label for an issuer-free login subject, or "" if invalid, blank, or prefixed with "auth:".
func LoginLabel(subject string) string {
	login, ok := ParseLogin(subject)
	if !ok || login.Issuer != "" || strings.Contains(login.Provider, ":") {
		return ""
	}
	provider, user := jsonx.PyStrip(login.Provider), jsonx.PyStrip(login.User)
	if provider == "" || user == "" {
		return ""
	}
	label := provider + ":" + user
	if strings.HasPrefix(label, "auth:") {
		return ""
	}
	return label
}

// SameOwner reports whether stored belongs to subject: directly equal, matching LoginLabel(subject), or matching the host owner via
// rule (one-way so non-host subjects never inherit host stamps).
func SameOwner(stored, subject string, rule *OwnerRule) bool {
	switch {
	case stored == subject:
		return true
	case stored == "" || subject == "":
		return false
	case stored == LoginLabel(subject):
		return true
	}
	return rule != nil && subject == rule.HostSubject && (loginSubject(stored, rule) || loginStamp(stored, rule))
}

// OwnersAgree reports whether two stored owner stamps refer to the same owner under SameOwner in either direction.
func OwnersAgree(first, second string, rule *OwnerRule) bool {
	return SameOwner(first, second, rule) || SameOwner(second, first, rule)
}

// ControlBinding encodes a history-control binding as the compact ASCII-escaped JSON array [profile, subject].
// Readers compare only the subject element, ignoring the originating profile.
func ControlBinding(profile, subject string) string {
	// Two strings always encode cleanly.
	data, _ := jsonx.Dumps([]any{profile, subject}, jsonx.Style{Compact: true})
	return string(data)
}

// BindingNames reports whether saved is a [profile, owner] binding with an owner belonging to subject under SameOwner.
func BindingNames(saved, subject string, rule *OwnerRule) bool {
	owner, ok := bindingOwner(saved)
	if !ok {
		return false
	}
	text, isText := owner.(string)
	return isText && SameOwner(text, subject, rule)
}

// BindingsAgree reports whether two stored history-control bindings represent the same owner, or are both nil.
func BindingsAgree(first, second *string, rule *OwnerRule) bool {
	switch {
	case first == nil || second == nil:
		return first == nil && second == nil
	case *first == *second:
		return true
	}
	a, ok := bindingOwner(*first)
	if !ok {
		return false
	}
	b, ok := bindingOwner(*second)
	if !ok {
		return false
	}
	x, xText := a.(string)
	y, yText := b.(string)
	switch {
	case xText && yText:
		return OwnersAgree(x, y, rule)
	case xText || yText:
		return false
	}
	return jsonx.Equal(a, b)
}

// bindingOwner extracts the non-null owner element from a [profile, owner] JSON array.
func bindingOwner(saved string) (any, bool) {
	value, err := jsonx.DecodeLoose([]byte(saved))
	if err != nil {
		return nil, false
	}
	pair, ok := value.([]any)
	if !ok || len(pair) != 2 || pair[1] == nil {
		return nil, false
	}
	if _, ok := pair[0].(string); !ok {
		return nil, false
	}
	return pair[1], true
}

// ownerLogin reports whether (provider, user) identifies the host owner under rule.
func ownerLogin(provider, user string, rule *OwnerRule) bool {
	if provider == nativeProvider {
		return jsonx.PyStrip(user) == rule.HostSubject
	}
	return rule.LoginProviders[provider]
}

// loginSubject reports whether value is a non-blank login subject belonging to the host owner under rule.
func loginSubject(value string, rule *OwnerRule) bool {
	login, ok := ParseLogin(value)
	return ok && jsonx.PyStrip(login.User) != "" && ownerLogin(login.Provider, login.User, rule)
}

// loginStamp reports whether value is a non-blank "provider:user" stamp belonging to the host owner under rule.
func loginStamp(value string, rule *OwnerRule) bool {
	provider, user, found := strings.Cut(value, ":")
	return found && jsonx.PyStrip(user) != "" && ownerLogin(provider, user, rule)
}
