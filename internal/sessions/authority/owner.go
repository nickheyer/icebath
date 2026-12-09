package authority

import (
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The owner rule decides whether a stored owner stamp, such as the subject in a history-control binding or the user id on a session with
// no route, belongs to a caller. icebath has one owner per computer: a stamp that a sign-in stored names that owner, while a local stamp
// names an operating system user and matches the account that owns this computer only. The host data the rule reads arrives as an
// OwnerRule. Without one, only an equal stamp or the provider:user label of the subject's own sign-in belongs to the subject.

// LoginPrefix starts the subject that a sign-in stores as an owner stamp: auth:v1: and the JSON array [provider, issuer, user].
const LoginPrefix = "auth:v1:"

// nativeProvider is the provider in the stamp of a native grant. The user in such a stamp is an operating system subject, never a
// sign-in, so it names the owner only when it is the host subject
const nativeProvider = "local"

// ErrHostOwner reports that the operating system named no user for this process, so the owner of this computer has no subject.
var ErrHostOwner = errors.New("icebath can't tell which user account it runs as, so it can't name the owner of this computer. " +
	"Start icebath from a signed-in user account.")

// Login is the sign-in that a login subject names: the provider that signed the user in, the issuer within that provider, which is
// empty when the provider has one, and the user.
type Login struct {
	Provider, Issuer, User string
}

// ParseLogin returns the sign-in that subject names when subject is a login subject: LoginPrefix followed by a JSON array of exactly
// three strings, read the way Python's json.loads reads it. Every other subject returns false. It is the one reader of the format, and
// each caller applies its own rule to the sign-in it returns.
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

// LoginLabel returns the provider:user label that a desktop client stamps on its rows for the sign-in that subject names, and an empty
// string when subject names no such label. Only a sign-in without an issuer maps, because the label drops the issuer. A provider with a
// colon, a provider or a user that is blank, and a label that would start like a login subject itself map to nothing. The provider and
// the user lose the whitespace at their ends, the way Python's str.strip cuts it.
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

// SameOwner reports whether the stored owner stamp belongs to subject: when the two are equal, when stored is the provider:user label
// of the sign-in that subject names, or, while subject is the host subject of rule, when stored is a stamp that a sign-in stored for
// the owner. Such a stamp is a login subject or a provider:user label with a user that is not blank, whose provider is a sign-in
// provider of rule, or whose provider is local with the host subject as its user. The rule is one way, so a subject other than the
// owner never gains the owner's stamps. An empty stamp is an absent stamp, and a nil rule reads every stamp strictly.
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

// OwnersAgree reports whether two stored owner stamps name the same owner: SameOwner holds one way round or the other. Checks that
// compare one stored stamp with another, rather than with a caller, use it.
func OwnersAgree(first, second string, rule *OwnerRule) bool {
	return SameOwner(first, second, rule) || SameOwner(second, first, rule)
}

// ControlBinding returns the history-control binding that an import or a history claim stores for a session: the compact JSON array
// [profile, subject], with every character past ASCII written as a \u escape. The profile is the home that writes the binding into
// this store, and BindingNames and BindingsAgree read only the subject back from it.
func ControlBinding(profile, subject string) string {
	// Two strings always encode, so Dumps has no error to return here
	data, _ := jsonx.Dumps([]any{profile, subject}, jsonx.Style{Compact: true})
	return string(data)
}

// BindingNames reports whether the stored history-control binding names subject: its owner half is a stamp that belongs to subject by
// SameOwner, so a binding that a sign-in stored belongs to the owner of this computer. Every reader of a binding asks this rather than
// comparing text. A binding that does not read as a JSON array of a profile string and an owner string names nobody.
func BindingNames(saved, subject string, rule *OwnerRule) bool {
	owner, ok := bindingOwner(saved)
	if !ok {
		return false
	}
	text, isText := owner.(string)
	return isText && SameOwner(text, subject, rule)
}

// BindingsAgree reports whether two stored history-control bindings name the same owner. Nil is an absent binding: two absent bindings
// agree and one absent binding agrees with nothing. Two equal texts agree. Otherwise both must read as bindings, and their owner halves
// agree by OwnersAgree when both are strings, and by Python equality when neither is.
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

// bindingOwner returns the owner half of a stored history-control binding, the JSON array [profile, owner] with a string profile, and
// false for a binding that does not read as one or has a null owner. The profile half is the home that wrote the binding into this
// store, so it decides nothing, and a store that moved with its home keeps its bindings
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

// ownerLogin reports whether a stored stamp of provider and user names the owner of this computer: a stamp of a native grant when its
// user is the host subject, and any other stamp when its provider is a sign-in provider of rule
func ownerLogin(provider, user string, rule *OwnerRule) bool {
	if provider == nativeProvider {
		return jsonx.PyStrip(user) == rule.HostSubject
	}
	return rule.LoginProviders[provider]
}

// loginSubject reports whether value is a login subject with a user that is not blank, which a sign-in stored for the owner
func loginSubject(value string, rule *OwnerRule) bool {
	login, ok := ParseLogin(value)
	return ok && jsonx.PyStrip(login.User) != "" && ownerLogin(login.Provider, login.User, rule)
}

// loginStamp reports whether value is a provider:user stamp with a user that is not blank, which a served dashboard stored for a
// sign-in of the owner. A stamp whose provider signs nobody in, such as a chat platform or a uid stamp, names someone else
func loginStamp(value string, rule *OwnerRule) bool {
	provider, user, found := strings.Cut(value, ":")
	return found && jsonx.PyStrip(user) != "" && ownerLogin(provider, user, rule)
}
