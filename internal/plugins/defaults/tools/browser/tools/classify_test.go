package tools

import (
	"slices"
	"strings"
	"testing"
)

// input constructs a visible control at the given page index.
func input(index int, typ, autocomplete, label string) control {
	return control{Index: index, Type: typ, Autocomplete: autocomplete, Label: label}
}

// TestClassifyLoginPicksOnlyLoginFields verifies login classification priority (autocomplete tokens, input type, then text) and exclusions.
func TestClassifyLoginPicksOnlyLoginFields(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		control control
		token   string
		score   int
	}{
		{"declared username", input(0, "text", "username", ""), "username", 100},
		{"declared password among other tokens", input(0, "password", "section-login Current-Password", ""), "current-password", 100},
		{"declared email", input(0, "text", "email", "Your login"), "email", 100},
		{"declared login outranks password text", input(0, "password", "current-password", "Confirm password"), "current-password", 100},
		{"password input", input(0, "password", "", "Password"), "current-password", 90},
		{"email input", input(0, "email", "", ""), "email", 85},
		{"phone input", input(0, "tel", "", ""), "tel", 85},
		{"email text", input(0, "text", "", "E-mail address"), "email", 75},
		{"full-width email text", input(0, "text", "", "Ｅｍａｉｌ"), "email", 75},
		{"email text with non-breaking hyphen", input(0, "text", "", "E‑mail"), "email", 75},
		{"phone text", input(0, "text", "", "Mobile number"), "tel", 75},
		{"username text", input(0, "text", "", "User name"), "username", 70},
		{"membership number", input(0, "text", "", "MileagePlus number"), "username", 70},
	} {
		got := classifyLogin(c.control)
		if got == nil || got.token != c.token || got.score != c.score {
			t.Errorf("%s classified as %+v, want %s at %d", c.name, got, c.token, c.score)
		}
	}
	for name, c := range map[string]control{
		"new password":          input(0, "password", "new-password", "Password"),
		"one-time code":         input(0, "text", "one-time-code", "Username"),
		"confirm password text": input(0, "password", "", "Confirm password"),
		"repeat password text":  input(0, "password", "", "Repeat  Password"),
		"create password name":  {Index: 0, Type: "password", Name: "create_password"},
		"new password label":    input(0, "text", "", "New password"),
		"search box":            input(0, "search", "", "Search"),
		"unrelated text input":  input(0, "text", "", "Coupon"),
	} {
		if got := classifyLogin(c); got != nil {
			t.Errorf("%s unexpectedly matched as login target: %+v", name, got)
		}
	}
	for name, c := range map[string]control{"new-password": input(0, "password", "new-password", ""), "one-time-code": input(0, "", "One-Time-Code", ""),
		"confirm text": input(0, "password", "", "Confirm Password")} {
		if !isExcludedLogin(c) {
			t.Errorf("%s should be excluded", name)
		}
	}
	if isExcludedLogin(input(0, "password", "current-password", "Password")) {
		t.Fatal("current-password should not be excluded")
	}
}

// TestClassifyCodesFindsSecondFactorFields verifies second-factor code detection in page order.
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
		t.Fatalf("code controls = %v, want %v", indexes, want)
	}
	if got[1].score != 100 || got[0].score != 70 {
		t.Fatalf("declared score = %d, text score = %d; want 100 and 70", got[1].score, got[0].score)
	}
}

// TestCodeFillsSplitOnlyAcrossAdjacentBoxesOfOneForm verifies splitting codes across adjacent boxes vs. filling the best single field.
func TestCodeFillsSplitOnlyAcrossAdjacentBoxesOfOneForm(t *testing.T) {
	t.Parallel()
	one, form, other := 1, 0, 1
	box := func(index int, form *int) classified {
		return classified{control: control{Index: index, Type: "text", MaxLength: &one, Form: form}, score: 100, token: "one-time-code"}
	}
	adjacentBoxes := []classified{box(5, &form), box(3, &form), box(4, &form), box(6, &form)}
	fills := codeFills(adjacentBoxes, "8142")
	if len(fills) != 4 {
		t.Fatalf("adjacent boxes fills = %+v, want 4", fills)
	}
	for i, want := range []fill{{3, "one-time-code", "8"}, {4, "one-time-code", "1"}, {5, "one-time-code", "4"}, {6, "one-time-code", "2"}} {
		if fills[i] != want {
			t.Fatalf("boxes fills = %+v", fills)
		}
	}
	whole := classified{control: control{Index: 9, Type: "text"}, score: 70, token: "one-time-code"}
	for name, codes := range map[string][]classified{
		"gap between boxes":         {box(3, &form), box(5, &form), box(6, &form), box(7, &form)},
		"boxes across two forms":    {box(3, &form), box(4, &other), box(5, &form), box(6, &form)},
		"fewer boxes than digits":   {box(3, &form), box(4, &form), box(5, &form)},
		"single code field":         {whole},
		"boxes beside a multi-char": {box(3, &form), whole},
	} {
		got := codeFills(codes, "8142")
		if len(got) != 1 || got[0].Value != "8142" {
			t.Errorf("%s: fills = %+v, want single full-code fill", name, got)
		}
	}
	if got := passwordFill([]classified{{control: control{Index: 4}, score: 90, token: "current-password"},
		{control: control{Index: 2}, score: 90, token: "current-password"}, {control: control{Index: 1}, score: 100, token: "username"}}, "pw"); len(got) != 1 ||
		got[0].Index != 2 {
		t.Fatalf("password fill = %+v, want index 2", got)
	}
	if passwordFill([]classified{{control: control{Index: 1}, score: 90, token: "current-password"}}, "") != nil {
		t.Fatal("empty password should produce nil fills")
	}
}

// guardOpening returns the required strict-mode and origin-check prefix for vault scripts.
func guardOpening(origin string) string {
	return "(() => {\n  \"use strict\";\n  if (window.location.origin !== " + jsonText(origin) + ") {\n"
}

// TestAValueEntersAScriptOnlyAsJSONText verifies single-pass JSON encoding of hostile values and leading origin verification.
func TestAValueEntersAScriptOnlyAsJSONText(t *testing.T) {
	t.Parallel()
	origin := "https://login.acme.test"
	nonce := "n1"
	hostile := `__SLOT__ __FILLS__ __ORIGIN_GUARD__ __OPTION_MATCH__ __EXPECTED_ORIGIN__ __UNSTAMP__ "); alert(1); ("</script>` + " "
	fills := []fill{{Index: 3, Token: "username", Value: hostile}, {Index: 4, Value: "pw-" + hostile}}
	for name, script := range map[string]string{"fill": fillJS(fills, origin, nonce), "verify": fillVerifyJS(fills, nonce, origin, true)} {
		if !strings.HasPrefix(script, guardOpening(origin)) {
			t.Errorf("%s script missing leading origin check:\n%.200s", name, script)
		}
		payload := jsonText(withTokens(fills))
		if strings.Count(script, payload) != 1 || strings.Index(script, payload) < len(guardOpening(origin)) {
			t.Errorf("%s script contains payload %d times, want 1 after guard", name, strings.Count(script, payload))
		}
		// Markers may only appear inside the JSON-encoded values payload.
		withoutPayload := strings.Replace(script, payload, "", 1)
		for _, marker := range []string{"__SLOT__", "__FILLS__", "__ORIGIN_GUARD__", "__OPTION_MATCH__", "__EXPECTED_ORIGIN__", "__UNSTAMP__"} {
			if strings.Contains(withoutPayload, marker) {
				t.Errorf("%s script left marker %s unreplaced", name, marker)
			}
		}
		if strings.Count(withoutPayload, slotJS(nonce)) != strings.Count(map[string]string{"fill": fillTemplate, "verify": verifyTemplate}[name], "__SLOT__") {
			t.Errorf("%s script slot count mismatch", name)
		}
		if strings.Contains(script, "</script>") || strings.Contains(script, " ") || strings.Contains(script, hostile) {
			t.Errorf("%s script leaked unescaped hostile value", name)
		}
	}
	if !strings.Contains(fillJS([]fill{{Index: 1, Value: "x"}}, origin, nonce), `"token":"current-password"`) {
		t.Fatal("default fill token should be current-password")
	}
}

// TestEveryVaultScriptIsGuardedAndStampedPerOperation verifies origin guards, secret isolation, and per-operation stamps across vault scripts.
func TestEveryVaultScriptIsGuardedAndStampedPerOperation(t *testing.T) {
	t.Parallel()
	origin := "https://login.acme.test"
	secret := "s3cr3t-value"
	fills := []fill{{Index: 2, Token: "current-password", Value: secret}}
	for name, script := range map[string]string{"focus": focusJS(fills, "n1", origin, true), "clear": clearJS(fills, "n1", origin)} {
		if !strings.HasPrefix(script, guardOpening(origin)) || strings.Contains(script, secret) {
			t.Errorf("%s script missing guard or leaked secret:\n%.200s", name, script)
		}
	}
	if check := originCheckJS(origin); !strings.Contains(check, "window.location.origin !== "+jsonText(origin)) || !strings.Contains(check, "origin_changed") {
		t.Fatalf("unexpected origin check script: %s", check)
	}
	if slotJS("n1") == slotJS("n2") || slotJS("n1") != `"`+stampAttr+`-n1"` {
		t.Fatalf("unexpected stamp attributes: %s and %s", slotJS("n1"), slotJS("n2"))
	}
	for name, script := range map[string]string{"inspect": inspectionJS("n1"), "unstamp": unstampJS("n1"), "fill": fillJS(fills, origin, "n1"),
		"verify": fillVerifyJS(fills, "n1", origin, true), "focus": focusJS(fills, "n1", origin, false), "clear": clearJS(fills, "n1", origin)} {
		if !strings.Contains(script, slotJS("n1")) || strings.Contains(script, stampAttr+"-n2") || strings.Contains(script, `"`+stampAttr+`"`) {
			t.Errorf("%s script did not use operation-specific stamp", name)
		}
	}
	if !strings.Contains(fillVerifyJS(fills, "n1", origin, false), "if (false)") || !strings.Contains(fillVerifyJS(fills, "n1", origin, true), "if (true)") {
		t.Fatal("fillVerifyJS did not respect unstamp flag")
	}
}

// TestClassifyCheckoutReadsAutocompleteThenText verifies that a payment or address control is named by its autocomplete token first,
// then by the first heuristic its label text matches, and that password and email inputs never match by text.
func TestClassifyCheckoutReadsAutocompleteThenText(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		control control
		token   string
		score   int
	}{
		{input(0, "text", "cc-number", ""), "cc-number", 100},
		{input(1, "text", "shipping country", ""), "country-name", 100},
		{input(2, "text", "", "Card number"), "cc-number", 70},
		{input(3, "text", "", "Name on card"), "cc-name", 70},
		{input(4, "text", "", "Security code"), "cc-csc", 70},
		{input(5, "text", "", "Expiry month"), "cc-exp-month", 70},
		{input(6, "text", "", "Expiration year"), "cc-exp-year", 70},
		{input(7, "text", "", "MM / YY"), "cc-exp", 70},
		{input(8, "text", "", "Address line 2"), "address-line2", 70},
		{input(9, "text", "", "Street address"), "address-line1", 70},
		{input(10, "text", "", "Town"), "address-level2", 70},
		{input(11, "text", "", "County"), "address-level1", 70},
		{input(12, "text", "", "Postcode"), "postal-code", 70},
		{input(13, "text", "", "Country"), "country-name", 70},
	} {
		got := classifyCheckout(c.control)
		if got == nil || got.token != c.token || got.score != c.score {
			t.Errorf("classifyCheckout(%q, %q) = %+v, want %s scored %d", c.control.Autocomplete, c.control.Label, got, c.token, c.score)
		}
	}
	for _, c := range []control{input(0, "password", "", "Card number"), input(1, "email", "", "Postal code"),
		input(2, "text", "", "Favorite color")} {
		if got := classifyCheckout(c); got != nil {
			t.Errorf("classifyCheckout(%q, %q) = %+v, want nil", c.Type, c.Label, got)
		}
	}
}

// TestLooksLikePhoneWantsSevenDigitsAndPhoneCharacters verifies that an identifier counts as a phone number only with seven or more
// digits and nothing beyond a leading parenthesis or plus, spaces, parentheses, dots and dashes.
func TestLooksLikePhoneWantsSevenDigitsAndPhoneCharacters(t *testing.T) {
	t.Parallel()
	for identifier, want := range map[string]bool{
		"+1 (555) 123-4567":   true,
		"(+44) 20 7946 0958":  true,
		"555.123.4567":        true,
		"12345":               false,
		"user-a@example.test": false,
		"+1 555 123 4567 ext": false,
		"555+123+4567":        false,
	} {
		if got := looksLikePhone(identifier); got != want {
			t.Errorf("looksLikePhone(%q) = %v, want %v", identifier, got, want)
		}
	}
}
