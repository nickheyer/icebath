package tools

import (
	"slices"
	"strings"
	"testing"
)

// A visible input as the inspection reports it, at its place on the page
func input(index int, typ, autocomplete, label string) control {
	return control{Index: index, Type: typ, Autocomplete: autocomplete, Label: label}
}

// Which controls are login fill targets and as what: a login token the page declares first, then the input's type, then its text; never a
// new, confirm, create or repeat password or a one-time code (upstream agent/vault_login_classifier.py)
func TestClassifyLoginPicksOnlyLoginFields(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		control control
		token   string
		score   int
	}{
		{"a declared username", input(0, "text", "username", ""), "username", 100},
		{"a declared password among other tokens", input(0, "password", "section-login Current-Password", ""), "current-password", 100},
		{"a declared email", input(0, "text", "email", "Your login"), "email", 100},
		{"a declared login outranks a password text", input(0, "password", "current-password", "Confirm password"), "current-password", 100},
		{"a password input", input(0, "password", "", "Password"), "current-password", 90},
		{"an email input", input(0, "email", "", ""), "email", 85},
		{"a phone input", input(0, "tel", "", ""), "tel", 85},
		{"an email text", input(0, "text", "", "E-mail address"), "email", 75},
		{"an email text in full width", input(0, "text", "", "Ｅｍａｉｌ"), "email", 75},
		{"an email text with a non-breaking hyphen", input(0, "text", "", "E‑mail"), "email", 75},
		{"a phone text", input(0, "text", "", "Mobile number"), "tel", 75},
		{"a username text", input(0, "text", "", "User name"), "username", 70},
		{"a membership number", input(0, "text", "", "MileagePlus number"), "username", 70},
	} {
		got := classifyLogin(c.control)
		if got == nil || got.token != c.token || got.score != c.score {
			t.Errorf("%s is classified %+v, want %s at %d", c.name, got, c.token, c.score)
		}
	}
	for name, c := range map[string]control{
		"a new password":            input(0, "password", "new-password", "Password"),
		"a one-time code":           input(0, "text", "one-time-code", "Username"),
		"a confirm password text":   input(0, "password", "", "Confirm password"),
		"a repeat password text":    input(0, "password", "", "Repeat  Password"),
		"a create password name":    {Index: 0, Type: "password", Name: "create_password"},
		"a new password label":      input(0, "text", "", "New password"),
		"a search box":              input(0, "search", "", "Search"),
		"a text with nothing known": input(0, "text", "", "Coupon"),
	} {
		if got := classifyLogin(c); got != nil {
			t.Errorf("%s is a login target: %+v", name, got)
		}
	}
	for name, c := range map[string]control{"new-password": input(0, "password", "new-password", ""), "one-time-code": input(0, "", "One-Time-Code", ""),
		"confirm text": input(0, "password", "", "Confirm Password")} {
		if !isExcludedLogin(c) {
			t.Errorf("%s is not excluded", name)
		}
	}
	if isExcludedLogin(input(0, "password", "current-password", "Password")) {
		t.Fatal("a current password is excluded")
	}
}

// Second factor code controls in page order: a declared one-time-code on any input, else a text, phone, number or password input whose text
// asks for a code
func TestClassifyCodesFindsSecondFactorFields(t *testing.T) {
	t.Parallel()
	controls := []control{
		input(0, "email", "", "Verification code"),
		input(1, "text", "", "Verification code"),
		input(2, "checkbox", "one-time-code", ""),
		input(3, "number", "", "Authentication code"),
		input(4, "tel", "", "SMS code"),
		input(5, "password", "", "OTP"),
		input(6, "", "", "2FA"),
		input(7, "text", "", "Passcode"),
		input(8, "text", "", "Promo code"),
		input(9, "text", "", "Security question"),
	}
	got := classifyCodes(controls)
	var indexes []int
	for _, c := range got {
		indexes = append(indexes, c.control.Index)
		if c.token != "one-time-code" {
			t.Errorf("control %d is a %s", c.control.Index, c.token)
		}
	}
	if want := []int{1, 2, 3, 4, 5, 6, 7}; !slices.Equal(indexes, want) {
		t.Fatalf("the code controls are %v, want %v", indexes, want)
	}
	if got[1].score != 100 || got[0].score != 70 {
		t.Fatalf("a declared code scores %d and a text one %d", got[1].score, got[0].score)
	}
}

// A code goes one digit per box when its single character boxes sit side by side in one form, else whole into the best field
func TestCodeFillsSplitOnlyAcrossAdjacentBoxesOfOneForm(t *testing.T) {
	t.Parallel()
	one, form, other := 1, 0, 1
	box := func(index int, form *int) classified {
		return classified{control: control{Index: index, Type: "text", MaxLength: &one, Form: form}, score: 100, token: "one-time-code"}
	}
	adjacentBoxes := []classified{box(5, &form), box(3, &form), box(4, &form), box(6, &form)}
	fills := codeFills(adjacentBoxes, "8142")
	if len(fills) != 4 {
		t.Fatalf("four adjacent boxes take %+v", fills)
	}
	for i, want := range []fill{{3, "one-time-code", "8"}, {4, "one-time-code", "1"}, {5, "one-time-code", "4"}, {6, "one-time-code", "2"}} {
		if fills[i] != want {
			t.Fatalf("the boxes take %+v", fills)
		}
	}
	whole := classified{control: control{Index: 9, Type: "text"}, score: 70, token: "one-time-code"}
	for name, codes := range map[string][]classified{
		"a gap between boxes":        {box(3, &form), box(5, &form), box(6, &form), box(7, &form)},
		"boxes of two forms":         {box(3, &form), box(4, &other), box(5, &form), box(6, &form)},
		"fewer boxes than digits":    {box(3, &form), box(4, &form), box(5, &form)},
		"one field for the code":     {whole},
		"boxes beside a whole field": {box(3, &form), whole},
	} {
		got := codeFills(codes, "8142")
		if len(got) != 1 || got[0].Value != "8142" {
			t.Errorf("for %s the code fills %+v", name, got)
		}
	}
	if got := passwordFill([]classified{{control: control{Index: 4}, score: 90, token: "current-password"},
		{control: control{Index: 2}, score: 90, token: "current-password"}, {control: control{Index: 1}, score: 100, token: "username"}}, "pw"); len(got) != 1 ||
		got[0].Index != 2 {
		t.Fatalf("the password goes to %+v", got)
	}
	if passwordFill([]classified{{control: control{Index: 1}, score: 90, token: "current-password"}}, "") != nil {
		t.Fatal("an empty password is filled")
	}
}

// The opening every script that carries a vault value or decides where one is typed must have, before anything else
func guardOpening(origin string) string {
	return "(() => {\n  \"use strict\";\n  if (window.location.origin !== " + jsonText(origin) + ") {\n"
}

// A value enters a script only as JSON text in one replacer pass: a value that spells a marker of the script, a quote or a closing script
// tag stays data, every marker of the template is filled once, and the script opens with the origin check before any value
func TestAValueEntersAScriptOnlyAsJSONText(t *testing.T) {
	t.Parallel()
	origin := "https://login.acme.test"
	nonce := "n1"
	hostile := `__SLOT__ __FILLS__ __ORIGIN_GUARD__ __OPTION_MATCH__ __EXPECTED_ORIGIN__ __UNSTAMP__ "); alert(1); ("</script>` + " "
	fills := []fill{{Index: 3, Token: "username", Value: hostile}, {Index: 4, Value: "pw-" + hostile}}
	for name, script := range map[string]string{"fill": fillJS(fills, origin, nonce), "verify": fillVerifyJS(fills, nonce, origin, true)} {
		if !strings.HasPrefix(script, guardOpening(origin)) {
			t.Errorf("the %s script does not open with the origin check:\n%.200s", name, script)
		}
		payload := jsonText(withTokens(fills))
		if strings.Count(script, payload) != 1 || strings.Index(script, payload) < len(guardOpening(origin)) {
			t.Errorf("the %s script holds the values %d times", name, strings.Count(script, payload))
		}
		// Each marker is left only where the value spells it, inside the JSON of the values
		withoutPayload := strings.Replace(script, payload, "", 1)
		for _, marker := range []string{"__SLOT__", "__FILLS__", "__ORIGIN_GUARD__", "__OPTION_MATCH__", "__EXPECTED_ORIGIN__", "__UNSTAMP__"} {
			if strings.Contains(withoutPayload, marker) {
				t.Errorf("the %s script left %s unfilled or read a value as it", name, marker)
			}
		}
		if strings.Count(withoutPayload, slotJS(nonce)) != strings.Count(map[string]string{"fill": fillTemplate, "verify": verifyTemplate}[name], "__SLOT__") {
			t.Errorf("the %s script names the stamp a different number of times than its template", name)
		}
		if strings.Contains(script, "</script>") || strings.Contains(script, " ") || strings.Contains(script, hostile) {
			t.Errorf("a value broke out of its JSON text in the %s script", name)
		}
	}
	if !strings.Contains(fillJS([]fill{{Index: 1, Value: "x"}}, origin, nonce), `"token":"current-password"`) {
		t.Fatal("a fill with no token is not a password's")
	}
}

// Scripts that decide where a value goes open with the origin check and are told no value; the stamp attribute is the operation's own,
// so two operations on one tab never touch each other's stamps
func TestEveryVaultScriptIsGuardedAndStampedPerOperation(t *testing.T) {
	t.Parallel()
	origin := "https://login.acme.test"
	secret := "s3cr3t-value"
	fills := []fill{{Index: 2, Token: "current-password", Value: secret}}
	for name, script := range map[string]string{"focus": focusJS(fills, "n1", origin, true), "clear": clearJS(fills, "n1", origin)} {
		if !strings.HasPrefix(script, guardOpening(origin)) || strings.Contains(script, secret) {
			t.Errorf("the %s script is not guarded or carries the value:\n%.200s", name, script)
		}
	}
	if check := originCheckJS(origin); !strings.Contains(check, "window.location.origin !== "+jsonText(origin)) || !strings.Contains(check, "origin_changed") {
		t.Fatalf("the origin check reads %s", check)
	}
	if slotJS("n1") == slotJS("n2") || slotJS("n1") != `"`+stampAttr+`-n1"` {
		t.Fatalf("the stamps are %s and %s", slotJS("n1"), slotJS("n2"))
	}
	for name, script := range map[string]string{"inspect": inspectionJS("n1"), "unstamp": unstampJS("n1"), "fill": fillJS(fills, origin, "n1"),
		"verify": fillVerifyJS(fills, "n1", origin, true), "focus": focusJS(fills, "n1", origin, false), "clear": clearJS(fills, "n1", origin)} {
		if !strings.Contains(script, slotJS("n1")) || strings.Contains(script, stampAttr+"-n2") || strings.Contains(script, `"`+stampAttr+`"`) {
			t.Errorf("the %s script does not stamp under its own operation", name)
		}
	}
	if !strings.Contains(fillVerifyJS(fills, "n1", origin, false), "if (false)") || !strings.Contains(fillVerifyJS(fills, "n1", origin, true), "if (true)") {
		t.Fatal("the read-back removes its stamps when told not to, or keeps them when told to")
	}
}
