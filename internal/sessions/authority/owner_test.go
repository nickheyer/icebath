package authority

import (
	"errors"
	"strings"
	"testing"
)

// Test constants for owner rule tests: host OS subject, non-owner OS subject, and sign-in subject.
const (
	ownerHost     = "uid:501"
	ownerStranger = "uid:999999"
	ownerLoginOf  = `auth:v1:["basic","","admin"]`
)

// ownerRuleOf returns an OwnerRule with ownerHost and four configured login providers.
func ownerRuleOf() *OwnerRule {
	return &OwnerRule{HostSubject: ownerHost, LoginProviders: map[string]bool{
		"basic": true, "self-hosted": true, "session-token": true, "server-internal": true,
	}}
}

// TestSameOwnerStamps verifies that sign-in and local host stamps match only the host owner, while other subjects match only themselves.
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
			t.Errorf("SameOwner(%q, stranger) = %v, want %v", c.stamp, got, c.stamp == ownerStranger)
		}
	}
	if SameOwner(ownerHost, "basic:admin", rule) {
		t.Error("sign-in subject matched host stamp")
	}
	if SameOwner("basic:admin", ownerHost, &OwnerRule{HostSubject: "uid:7", LoginProviders: rule.LoginProviders}) {
		t.Error("sign-in stamp matched non-host subject")
	}
}

// TestSameOwnerWithoutRule checks strict matching when rule is nil.
func TestSameOwnerWithoutRule(t *testing.T) {
	if SameOwner("basic:admin", ownerHost, nil) {
		t.Error("sign-in stamp matched without rule")
	}
	if !SameOwner(ownerHost, ownerHost, nil) {
		t.Error("identical subject did not match")
	}
	if !SameOwner("sso:alice", `auth:v1:["sso","","alice"]`, nil) {
		t.Error("provider:user label did not match issuer-free login subject")
	}
	if SameOwner("sso:alice", `auth:v1:["sso","https://idp","alice"]`, nil) {
		t.Error("provider:user label should not match login subject with issuer")
	}
	if !SameOwner("", "", nil) || SameOwner("", ownerHost, ownerRuleOf()) || SameOwner(ownerHost, "", ownerRuleOf()) {
		t.Error("empty stamp or subject matched non-empty target")
	}
}

// TestOwnersAgree verifies bidirectional owner stamp agreement under SameOwner.
func TestOwnersAgree(t *testing.T) {
	rule := ownerRuleOf()
	if !OwnersAgree("basic:admin", ownerHost, rule) || !OwnersAgree(ownerHost, "basic:admin", rule) {
		t.Error("sign-in stamp and host subject did not agree under rule")
	}
	if OwnersAgree("telegram:42", ownerHost, rule) || OwnersAgree("basic:admin", ownerHost, nil) {
		t.Error("distinct owners unexpectedly agreed")
	}
}

// TestBindingsCompare verifies BindingNames and BindingsAgree across valid and malformed history-control bindings.
func TestBindingsCompare(t *testing.T) {
	rule := ownerRuleOf()
	webapp, owner := ControlBinding("default", ownerLoginOf), `["default", "uid:501"]`
	if !BindingNames(webapp, ownerHost, rule) || BindingNames(webapp, ownerStranger, rule) {
		t.Error("sign-in binding matched wrong subject")
	}
	if !BindingNames(owner, ownerHost, nil) {
		t.Error("spaced binding JSON did not match its own subject")
	}
	for _, unread := range []string{"not json", `[null, "uid:501"]`, `[1, "uid:501"]`, `["default", "uid:501", "x"]`, `["default"]`,
		`{"default": "uid:501"}`, `"du"`, `["default", null]`, `["default", 501]`} {
		if BindingNames(unread, ownerHost, rule) {
			t.Errorf("BindingNames(%s) unexpectedly matched host owner", unread)
		}
	}
	text := func(s string) *string { return &s }
	if !BindingsAgree(nil, nil, rule) || BindingsAgree(nil, text(owner), rule) || BindingsAgree(text(owner), nil, rule) {
		t.Error("nil binding agreement mismatch")
	}
	if !BindingsAgree(text(webapp), text(owner), rule) || BindingsAgree(text(webapp), text(owner), nil) {
		t.Error("sign-in and owner bindings agreement mismatch")
	}
	if BindingsAgree(text(owner), text("not json"), rule) || BindingsAgree(text(`["a", null]`), text(`["b", null]`), rule) {
		t.Error("malformed or null-owner bindings unexpectedly agreed")
	}
	if !BindingsAgree(text("not json"), text("not json"), rule) {
		t.Error("identical raw binding strings did not agree")
	}
	if !BindingsAgree(text(`["a", 5]`), text(`["b", 5.0]`), rule) || BindingsAgree(text(`["a", 5]`), text(`["b", "5"]`), rule) {
		t.Error("non-string owner equality mismatch")
	}
}

// TestBindingFollowsItsStore verifies that the profile element of a history-control binding does not affect ownership checks.
func TestBindingFollowsItsStore(t *testing.T) {
	rule := ownerRuleOf()
	departed, moved := ControlBinding("/mac/home", ownerHost), ControlBinding("/cloud", ownerHost)
	if !BindingNames(departed, ownerHost, rule) || BindingNames(departed, ownerStranger, rule) {
		t.Error("binding from different home matched wrong subject")
	}
	if !BindingsAgree(&departed, &moved, rule) {
		t.Error("bindings for same owner across homes did not agree")
	}
	stranger := ControlBinding("/cloud", ownerStranger)
	if BindingsAgree(&departed, &stranger, rule) {
		t.Error("bindings for different owners agreed")
	}
}

// TestControlBinding verifies ASCII-escaped compact JSON output from ControlBinding.
func TestControlBinding(t *testing.T) {
	if got := ControlBinding("default", ownerHost); got != `["default","uid:501"]` {
		t.Errorf("ControlBinding = %s", got)
	}
	if got := ControlBinding("/home/é", ownerLoginOf); got != `["/home/`+escaped("00e9")+`","auth:v1:[\"basic\",\"\",\"admin\"]"]` {
		t.Errorf("ControlBinding escapes = %s", got)
	}
}

// TestLoginLabel verifies provider:user label formatting and rejection of issuers, colons, blanks, and auth: prefixes.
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
			t.Errorf("LoginLabel(%s) = %q, want empty", subject, got)
		}
	}
}

// TestParseLogin verifies parsing of auth:v1:[provider, issuer, user] subjects.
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
			t.Errorf("ParseLogin(%q) unexpectedly succeeded", subject)
		}
	}
}

// TestHostOwnerError verifies that ErrHostOwner is a single-line sentence ending with a period.
func TestHostOwnerError(t *testing.T) {
	text := ErrHostOwner.Error()
	if !strings.HasSuffix(text, ".") || strings.Contains(text, "\n") || !errors.Is(ErrHostOwner, ErrHostOwner) {
		t.Errorf("ErrHostOwner = %q, want single-line sentences", text)
	}
}
