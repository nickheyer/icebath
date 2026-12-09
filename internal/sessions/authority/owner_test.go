package authority

import (
	"errors"
	"strings"
	"testing"
)

// ownerHost is the host subject of the rule that the owner tests read stamps by, ownerStranger is another operating system user, and
// ownerLoginOf is the subject a sign-in of the owner stored
const (
	ownerHost     = "uid:501"
	ownerStranger = "uid:999999"
	ownerLoginOf  = `auth:v1:["basic","","admin"]`
)

// ownerRuleOf returns the rule that the owner tests read stamps by: the host subject and four sign-in providers
func ownerRuleOf() *OwnerRule {
	return &OwnerRule{HostSubject: ownerHost, LoginProviders: map[string]bool{
		"basic": true, "self-hosted": true, "session-token": true, "server-internal": true,
	}}
}

// TestSameOwnerStamps checks that, while the subject is the host owner, a sign-in stamp and a local stamp of this computer's account
// are the owner's, and that any other subject owns only its own stamp.
func TestSameOwnerStamps(t *testing.T) {
	rule := ownerRuleOf()
	cases := []struct {
		stamp string
		owned bool
	}{
		{"basic:admin", true},
		{"local:" + ownerHost, true},
		{"local: " + ownerHost + " ", true},
		{`auth:v1:["self-hosted","https://idp","sub"]`, true},
		{`auth:v1:["local","","` + ownerHost + `"]`, true},
		{`auth:v1:["session-token","","owner"]`, true},
		{"local:uid:999999", false},
		{`auth:v1:["local","","uid:999999"]`, false},
		{"telegram:42", false},
		{ownerStranger, false},
		{"partner:account", false},
		{`auth:v1:["","","x"]`, false},
		{`auth:v1:["basic","","  "]`, false},
		{"basic:", false},
		{"basic: ", false},
		{"basic", false},
	}
	for _, c := range cases {
		if got := SameOwner(c.stamp, ownerHost, rule); got != c.owned {
			t.Errorf("SameOwner(%q, host) = %v, want %v", c.stamp, got, c.owned)
		}
		if got := SameOwner(c.stamp, ownerStranger, rule); got != (c.stamp == ownerStranger) {
			t.Errorf("SameOwner(%q, stranger) = %v, want only the stranger's own stamp", c.stamp, got)
		}
	}
	if SameOwner(ownerHost, "basic:admin", rule) {
		t.Error("the rule runs both ways: a sign-in subject gained the host owner's stamp")
	}
	if SameOwner("basic:admin", ownerHost, &OwnerRule{HostSubject: "uid:7", LoginProviders: rule.LoginProviders}) {
		t.Error("a sign-in stamp belonged to a subject that is not the host subject of the rule")
	}
}

// TestSameOwnerWithoutRule checks the strict reading: without a rule no sign-in stamp is the owner's, while a stamp equal to the
// subject and the provider:user label of the subject's own sign-in still are. An empty stamp or subject belongs to nothing else.
func TestSameOwnerWithoutRule(t *testing.T) {
	if SameOwner("basic:admin", ownerHost, nil) {
		t.Error("without a rule a sign-in stamp was the host owner's")
	}
	if !SameOwner(ownerHost, ownerHost, nil) {
		t.Error("a stamp equal to the subject was not its own")
	}
	if !SameOwner("sso:alice", `auth:v1:["sso","","alice"]`, nil) {
		t.Error("the provider:user label of the subject's sign-in was not its own")
	}
	if SameOwner("sso:alice", `auth:v1:["sso","https://idp","alice"]`, nil) {
		t.Error("a sign-in with an issuer claimed the label that drops the issuer")
	}
	if !SameOwner("", "", nil) || SameOwner("", ownerHost, ownerRuleOf()) || SameOwner(ownerHost, "", ownerRuleOf()) {
		t.Error("an empty stamp or an empty subject matched something other than itself")
	}
}

// TestOwnersAgree checks that two stored stamps agree when either one belongs to the other under the rule.
func TestOwnersAgree(t *testing.T) {
	rule := ownerRuleOf()
	if !OwnersAgree("basic:admin", ownerHost, rule) || !OwnersAgree(ownerHost, "basic:admin", rule) {
		t.Error("a sign-in stamp and the host subject do not agree under the rule")
	}
	if OwnersAgree("telegram:42", ownerHost, rule) || OwnersAgree("basic:admin", ownerHost, nil) {
		t.Error("stamps agreed that name two owners")
	}
}

// TestBindingsCompare checks that a binding names a subject when its owner half belongs to the subject under the rule, and that two
// bindings agree when both are absent or both name one owner, whichever separators Python's json.dumps wrote them with.
func TestBindingsCompare(t *testing.T) {
	rule := ownerRuleOf()
	webapp, owner := ControlBinding("default", ownerLoginOf), `["default", "uid:501"]`
	if !BindingNames(webapp, ownerHost, rule) || BindingNames(webapp, ownerStranger, rule) {
		t.Error("the binding a sign-in stored does not name exactly the host owner")
	}
	if !BindingNames(owner, ownerHost, nil) {
		t.Error("a binding with spaced separators does not name its own subject")
	}
	for _, unread := range []string{"not json", `[null, "uid:501"]`, `[1, "uid:501"]`, `["default", "uid:501", "x"]`, `["default"]`,
		`{"default": "uid:501"}`, `"du"`, `["default", null]`, `["default", 501]`} {
		if BindingNames(unread, ownerHost, rule) {
			t.Errorf("BindingNames(%s) named the host owner", unread)
		}
	}
	text := func(s string) *string { return &s }
	if !BindingsAgree(nil, nil, rule) || BindingsAgree(nil, text(owner), rule) || BindingsAgree(text(owner), nil, rule) {
		t.Error("absent bindings do not agree only with each other")
	}
	if !BindingsAgree(text(webapp), text(owner), rule) || BindingsAgree(text(webapp), text(owner), nil) {
		t.Error("a sign-in binding and an owner binding do not agree under the rule alone")
	}
	if BindingsAgree(text(owner), text("not json"), rule) || BindingsAgree(text(`["a", null]`), text(`["b", null]`), rule) {
		t.Error("a binding agreed with one that names nobody")
	}
	if !BindingsAgree(text("not json"), text("not json"), rule) {
		t.Error("two equal binding texts do not agree")
	}
	if !BindingsAgree(text(`["a", 5]`), text(`["b", 5.0]`), rule) || BindingsAgree(text(`["a", 5]`), text(`["b", "5"]`), rule) {
		t.Error("owner halves that are not text do not compare by Python equality")
	}
}

// TestBindingFollowsItsStore checks that the profile half of a binding, the home that wrote it into this store, decides nothing: a
// binding written under an older home still names its owner and agrees with one written under the new home.
func TestBindingFollowsItsStore(t *testing.T) {
	rule := ownerRuleOf()
	departed, moved := ControlBinding("/mac/home", ownerHost), ControlBinding("/cloud", ownerHost)
	if !BindingNames(departed, ownerHost, rule) || BindingNames(departed, ownerStranger, rule) {
		t.Error("a binding from an older home does not name exactly its owner")
	}
	if !BindingsAgree(&departed, &moved, rule) {
		t.Error("bindings of one owner from two homes do not agree")
	}
	stranger := ControlBinding("/cloud", ownerStranger)
	if BindingsAgree(&departed, &stranger, rule) {
		t.Error("bindings of two owners agree")
	}
}

// TestControlBinding checks the stored binding text: the compact JSON array of the profile and the subject, with every character past
// ASCII escaped the way Python's json.dumps writes it by default.
func TestControlBinding(t *testing.T) {
	if got := ControlBinding("default", ownerHost); got != `["default","uid:501"]` {
		t.Errorf("ControlBinding = %s", got)
	}
	if got := ControlBinding("/home/é", ownerLoginOf); got != `["/home/`+escaped("00e9")+`","auth:v1:[\"basic\",\"\",\"admin\"]"]` {
		t.Errorf("ControlBinding escapes as %s", got)
	}
}

// TestLoginLabel checks the provider:user label of a sign-in: only a sign-in without an issuer maps, the provider and the user lose the
// whitespace at their ends, and a label that would read as a subject itself maps to nothing.
func TestLoginLabel(t *testing.T) {
	if got := LoginLabel(`auth:v1:["basic","","e2e"]`); got != "basic:e2e" {
		t.Errorf("LoginLabel = %q, want basic:e2e", got)
	}
	if got := LoginLabel(`auth:v1:[" basic ",""," e2e "]`); got != "basic:e2e" {
		t.Errorf("LoginLabel with spaces = %q, want basic:e2e", got)
	}
	for _, subject := range []string{
		`auth:v1:["basic","https://idp.example","e2e"]`,
		`auth:v1:["basic","",""]`,
		`auth:v1:["basic","","  "]`,
		`auth:v1:["ba:sic","","e2e"]`,
		`auth:v1:["","","e2e"]`,
		`auth:v1:["auth","","v1:[\"x\"]"]`,
		`auth:v1:"basic"`,
		ownerHost,
		"",
	} {
		if got := LoginLabel(subject); got != "" {
			t.Errorf("LoginLabel(%s) = %q, want no label", subject, got)
		}
	}
}

// TestParseLogin checks the one reader of the login subject: LoginPrefix and a JSON array of three texts, read as json.loads reads it.
func TestParseLogin(t *testing.T) {
	login, ok := ParseLogin(`auth:v1: ["basic", "https://idp", "e2e"] `)
	if !ok || login != (Login{Provider: "basic", Issuer: "https://idp", User: "e2e"}) {
		t.Errorf("ParseLogin = %+v, %v", login, ok)
	}
	escapes := `auth:v1:["` + escaped("00e9") + `","","` + escaped("d83d") + escaped("de00") + `"]`
	if login, ok := ParseLogin(escapes); !ok || login.Provider != "é" || login.User != "\U0001F600" {
		t.Errorf("ParseLogin with escapes = %+v, %v", login, ok)
	}
	for _, subject := range []string{ownerHost, `auth:v1:"basic"`, `auth:v1:[1,2,3]`, `auth:v1:["a","b"]`, `auth:v1:[`,
		`auth:v1:["a","b","c","d"]`, `auth:v1:["a",null,"c"]`, string(rune(0xfeff)) + `auth:v1:["a","b","c"]`,
		`auth:v2:["a","b","c"]`} {
		if _, ok := ParseLogin(subject); ok {
			t.Errorf("ParseLogin(%q) read a sign-in", subject)
		}
	}
}

// TestHostOwnerError checks that the error for a computer without a named user is one plain sentence.
func TestHostOwnerError(t *testing.T) {
	text := ErrHostOwner.Error()
	if !strings.HasSuffix(text, ".") || strings.Contains(text, "\n") || !errors.Is(ErrHostOwner, ErrHostOwner) {
		t.Errorf("ErrHostOwner = %q, want plain sentences", text)
	}
}
