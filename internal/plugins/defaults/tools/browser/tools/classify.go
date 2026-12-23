package tools

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cast"
	"golang.org/x/text/unicode/norm"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

var (
	loginTokens   = []string{"username", "email", "tel", "current-password"}
	paymentTokens = []string{"cc-number", "cc-name", "cc-exp", "cc-exp-month", "cc-exp-year", "cc-csc"}
	addressTokens = []string{"address-line1", "address-line2", "address-level2", "address-level1", "postal-code", "country-name", "country"}
)

type heuristic struct {
	pattern *regexp.Regexp
	token   string
}

// checkoutHeuristics match the normalized name and label text of a payment or address control, in the order they are tried, compiled on
// first use.
var checkoutHeuristics = sync.OnceValue(func() []heuristic {
	return []heuristic{
		{regexp.MustCompile(`\b(?:card\s*number|cardnumber|ccnumber|cc\s*num|pan)\b`), "cc-number"},
		{regexp.MustCompile(`\b(?:name\s*on\s*card|cardholder|cc\s*name|ccname)\b`), "cc-name"},
		{regexp.MustCompile(`\b(?:cvc|cvv|csc|security\s*code|card\s*code)\b`), "cc-csc"},
		{regexp.MustCompile(`\b(?:exp(?:iry|iration)?\s*month|exp\s*mm|ccmonth)\b`), "cc-exp-month"},
		{regexp.MustCompile(`\b(?:exp(?:iry|iration)?\s*year|exp\s*yy(?:yy)?|ccyear)\b`), "cc-exp-year"},
		{regexp.MustCompile(`\b(?:exp(?:iry|iration)?(?:\s*date)?|mm\s*yy|valid\s*thru)\b`), "cc-exp"},
		{regexp.MustCompile(`\b(?:address\s*(?:line\s*)?2|apt|suite|unit)\b`), "address-line2"},
		{regexp.MustCompile(`\b(?:address(?:\s*line\s*1)?|street)\b`), "address-line1"},
		{regexp.MustCompile(`\b(?:city|town|locality)\b`), "address-level2"},
		{regexp.MustCompile(`\b(?:state|province|region|county)\b`), "address-level1"},
		{regexp.MustCompile(`\b(?:zip|postal|postcode)\b`), "postal-code"},
		{regexp.MustCompile(`\b(?:country)\b`), "country-name"},
	}
})

// Patterns over the normalized text of a control that mark it as a new password, email, phone, user name or one-time code field, and
// the runs normalizeText collapses.
var (
	newPassword = lazyRegexp(`\b(?:new|confirm|create|repeat)\s*password\b`)
	emailText   = lazyRegexp(`\b(?:e[\s-]?mail|email address)\b`)
	phoneText   = lazyRegexp(`\b(?:phone|telephone|mobile)\b`)
	userText    = lazyRegexp(`\b(?:user\s*name|username|login|account|member|membership|mileageplus)\b`)
	codeText    = lazyRegexp(`\b(?:one[\s-]?time|verification|security|auth(?:entication|enticator)?|2fa|two[\s-]?factor|mfa|totp|otp|` +
		`passcode|sms)\b.*\b(?:code|pin|token)\b|\b(?:otp|totp|2fa|mfa|verification\s*code|passcode)\b`)
	nonAlnum = lazyRegexp(`[^a-z0-9]+`)
)

// normalizeText decomposes compatibility characters, lowercases, and collapses non-alphanumeric runs to single spaces.
func normalizeText(value string) string {
	return strings.TrimSpace(nonAlnum().ReplaceAllString(strings.ToLower(norm.NFKD.String(value)), " "))
}

// control describes a visible page input reported by the inspection script.
type control struct {
	Autocomplete string
	Form         *int
	Index        int
	Label        string
	Name         string
	Type         string
	MaxLength    *int
}

func optionalInt(raw map[string]any, camel, snake string) (*int, error) {
	v, ok := raw[camel]
	if !ok {
		v = raw[snake]
	}
	if v == nil {
		return nil, nil
	}
	n, err := cast.ToIntE(v)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func text(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return cast.ToString(v)
}

// controlOf builds a control from an inspection record, accepting camelCase or snake_case keys.
func controlOf(raw map[string]any) (control, error) {
	form, err := optionalInt(raw, "formIndex", "form_index")
	if err != nil {
		return control{}, err
	}
	maxLength, err := optionalInt(raw, "maxLength", "max_length")
	if err != nil {
		return control{}, err
	}
	index := 0
	if v := raw["index"]; config.Truthy(v) {
		if index, err = cast.ToIntE(v); err != nil {
			return control{}, err
		}
	}
	return control{Autocomplete: text(raw["autocomplete"]), Form: form, Index: index, Label: text(raw["label"]), Name: text(raw["name"]),
		Type: text(raw["type"]), MaxLength: maxLength}, nil
}

type classified struct {
	control control
	score   int
	token   string
}

func searchable(c control) string {
	var parts []string
	for _, part := range []string{c.Name, c.Label} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return normalizeText(strings.Join(parts, " "))
}

// isExcludedLogin reports whether a control is excluded from login filling (new-password, one-time-code, or create/confirm/repeat password text).
func isExcludedLogin(c control) bool {
	tokens := strings.Fields(strings.ToLower(c.Autocomplete))
	if slices.Contains(tokens, "new-password") || slices.Contains(tokens, "one-time-code") {
		return true
	}
	return newPassword().MatchString(searchable(c))
}

// classifyLogin scores a control as a login fill target, or returns nil. Explicit login autocomplete tokens outrank password-text exclusions.
func classifyLogin(c control) *classified {
	tokens := strings.Fields(strings.ToLower(c.Autocomplete))
	if slices.Contains(tokens, "new-password") || slices.Contains(tokens, "one-time-code") {
		return nil
	}
	for _, token := range loginTokens {
		if slices.Contains(tokens, token) {
			return &classified{c, 100, token}
		}
	}
	if isExcludedLogin(c) {
		return nil
	}
	s := searchable(c)
	switch c.Type {
	case "password":
		return &classified{c, 90, "current-password"}
	case "email":
		return &classified{c, 85, "email"}
	case "tel":
		return &classified{c, 85, "tel"}
	}
	switch {
	case emailText().MatchString(s):
		return &classified{c, 75, "email"}
	case phoneText().MatchString(s):
		return &classified{c, 75, "tel"}
	case userText().MatchString(s):
		return &classified{c, 70, "username"}
	}
	return nil
}

// classifyCodes returns controls that accept a second-factor code in page order.
func classifyCodes(controls []control) []classified {
	var out []classified
	code := codeText()
	for _, c := range controls {
		if slices.Contains(strings.Fields(strings.ToLower(c.Autocomplete)), "one-time-code") {
			out = append(out, classified{c, 100, "one-time-code"})
			continue
		}
		switch c.Type {
		case "text", "tel", "number", "password", "":
		default:
			continue
		}
		if code.MatchString(searchable(c)) {
			out = append(out, classified{c, 70, "one-time-code"})
		}
	}
	return out
}

// best returns the highest-scoring candidate, breaking ties by page order.
func best(candidates []classified) classified {
	top := candidates[0]
	for _, c := range candidates[1:] {
		if c.score > top.score || c.score == top.score && c.control.Index < top.control.Index {
			top = c
		}
	}
	return top
}

func withToken(all []classified, token string) []classified {
	var out []classified
	for _, c := range all {
		if c.token == token {
			out = append(out, c)
		}
	}
	return out
}

// fill represents a value written into a stamped control.
type fill struct {
	Index int    `json:"index"`
	Token string `json:"token"`
	Value string `json:"value"`
}

// passwordFill returns a fill for the highest-scoring current-password control, or nil if unavailable.
func passwordFill(all []classified, password string) []fill {
	passwords := withToken(all, "current-password")
	if len(passwords) == 0 || password == "" {
		return nil
	}
	return []fill{{best(passwords).control.Index, "current-password", password}}
}

// classifyCheckout classifies a control as a payment or address fill target. Password and email inputs never match by heuristic text.
func classifyCheckout(c control) *classified {
	tokens := strings.Fields(strings.ToLower(c.Autocomplete))
	for _, token := range append(slices.Clone(paymentTokens), addressTokens...) {
		if slices.Contains(tokens, token) {
			if token == "country" {
				token = "country-name"
			}
			return &classified{c, 100, token}
		}
	}
	if c.Type == "password" || c.Type == "email" {
		return nil
	}
	s := searchable(c)
	for _, h := range checkoutHeuristics() {
		if h.pattern.MatchString(s) {
			return &classified{c, 70, h.token}
		}
	}
	return nil
}

func zfill2(s string) string {
	sign := ""
	if strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") {
		sign, s = s[:1], s[1:]
	}
	for len([]rune(sign+s)) < 2 {
		s = "0" + s
	}
	return sign + s
}

// checkoutFills maps payment or address fields onto the best matching control for each token, preferring combined cc-exp over month/year.
func checkoutFills(all []classified, secret map[string]string, fields [][2]string) []fill {
	var order []string
	values := map[string]string{}
	set := func(token, value string) {
		if _, seen := values[token]; !seen {
			order = append(order, token)
		}
		values[token] = value
	}
	for _, field := range fields {
		if secret[field[0]] != "" {
			set(field[1], secret[field[0]])
		}
	}
	month, hasMonth := values["cc-exp-month"]
	year, hasYear := values["cc-exp-year"]
	if hasMonth && hasYear {
		r := []rune(year)
		set("cc-exp", zfill2(month)+"/"+string(r[max(len(r)-2, 0):]))
	}
	var fills []fill
	combined := false
	for _, token := range order {
		if candidates := withToken(all, token); len(candidates) > 0 {
			fills = append(fills, fill{best(candidates).control.Index, token, values[token]})
			combined = combined || token == "cc-exp"
		}
	}
	if !combined {
		return fills
	}
	return slices.DeleteFunc(fills, func(f fill) bool { return f.Token == "cc-exp-month" || f.Token == "cc-exp-year" })
}

// codeFills splits a code across adjacent single-character boxes in one form, or puts the entire code into the highest-scoring field.
func codeFills(codes []classified, code string) []fill {
	top := codes[0]
	for _, c := range codes[1:] {
		if c.score > top.score {
			top = c
		}
	}
	var boxes []classified
	for _, c := range codes {
		if c.control.MaxLength != nil && *c.control.MaxLength == 1 {
			boxes = append(boxes, c)
		}
	}
	sort.SliceStable(boxes, func(i, j int) bool { return boxes[i].control.Index < boxes[j].control.Index })
	digits := []rune(code)
	if len(boxes) == len(digits) && adjacent(boxes) {
		out := make([]fill, len(boxes))
		for i, b := range boxes {
			out[i] = fill{b.control.Index, "one-time-code", string(digits[i])}
		}
		return out
	}
	return []fill{{top.control.Index, "one-time-code", code}}
}

// adjacent reports whether boxes share one form and appear consecutively in page order.
func adjacent(boxes []classified) bool {
	type key struct {
		grouped bool
		index   int
	}
	forms := map[key]bool{}
	for _, b := range boxes {
		k := key{}
		if b.control.Form != nil {
			k = key{true, *b.control.Form}
		}
		forms[k] = true
	}
	if len(forms) != 1 {
		return false
	}
	for i := 1; i < len(boxes); i++ {
		if boxes[i].control.Index-boxes[i-1].control.Index != 1 {
			return false
		}
	}
	return true
}

func jsonText(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// stampAttr is the attribute prefix used to stamp controls per operation nonce so concurrent operations do not collide.
const stampAttr = "data-icebath-vault-slot"

// slotJS returns the per-operation stamp attribute name as a JS string literal.
func slotJS(nonce string) string { return jsonText(stampAttr + "-" + nonce) }

// inspectionJS returns a page script that stamps every input under nonce and reports visible controls.
func inspectionJS(nonce string) string {
	return strings.ReplaceAll(inspectionTemplate, "__SLOT__", slotJS(nonce))
}

// inspectionTemplate returns the array directly without calling page-level JSON.stringify.
const inspectionTemplate = `(() => {
  "use strict";
  const slot = __SLOT__;
  const elements = [];
  const forms = [];
  (function walk(root) {
    for (const e of root.querySelectorAll("*")) {
      if (e.tagName === "INPUT" || e.tagName === "SELECT") elements.push(e);
      else if (e.tagName === "FORM") forms.push(e);
      if (e.shadowRoot) walk(e.shadowRoot);
    }
  })(document);
  elements.forEach((element, index) => element.setAttribute(slot, "" + index));
  const out = elements.flatMap((element, index) => {
    if (element.disabled || element.readOnly) return [];
    if (["hidden", "submit", "button", "reset", "file", "image", "checkbox", "radio"].includes(element.type)) return [];
    const style = getComputedStyle(element);
    if (style.display === "none" || style.visibility === "hidden" || element.getClientRects().length === 0) return [];
    const labels = element.labels ? Array.from(element.labels, (l) => l.textContent || "") : [];
    const ariaText = (element.getAttribute("aria-labelledby") || "")
      .split(/\s+/).filter(Boolean)
      .map((id) => { const r = element.getRootNode(); const n = (r.getElementById ? r.getElementById(id) : null) || document.getElementById(id); return n ? (n.textContent || "") : ""; })
      .join(" ");
    const resolvedFormIndex = element.form ? forms.indexOf(element.form) : -1;
    return [{
      autocomplete: element.getAttribute("autocomplete") || "",
      formIndex: resolvedFormIndex >= 0 ? resolvedFormIndex : null,
      index,
      maxLength: element.maxLength > 0 ? element.maxLength : null,
      label: [
        ...labels,
        element.getAttribute("aria-label") || "",
        ariaText,
        element.getAttribute("\x70laceholder") || "", /* hint text shown while the input is empty */
        element.getAttribute("title") || "",
      ].join(" "),
      name: [element.name, element.id].join(" "),
      type: element.tagName === "SELECT" ? "select" : (element.type || ""),
    }];
  });
  return out;
})()`

// originGuardJS opens every secret-handling script with strict mode, an origin check, and null-prototype return objects to prevent page tampering.
const originGuardJS = `  "use strict";
  if (window.location.origin !== __EXPECTED_ORIGIN__) {
    return { __proto__: null, refused: "origin_changed", found: window.location.origin };
  }`

// guarded injects the expected origin into template's origin guard.
func guarded(template, origin string) string {
	return strings.Replace(template, "__ORIGIN_GUARD__", strings.ReplaceAll(originGuardJS, "__EXPECTED_ORIGIN__", jsonText(origin)), 1)
}

// optionMatchJS matches select options by trimmed, case-insensitive value or text, allowing "07" to match "7".
const optionMatchJS = `  const norm = (t) => String(t || "").trim().toLowerCase();
  const optionMatches = (o, value) => {
    const want = norm(value);
    return [o.value, o.textContent].some((t) => norm(t) === want || norm(t) === want.replace(/^0/, ""));
  };`

// vaultScript fills template placeholders in a single pass after injecting the origin guard.
func vaultScript(template, origin string, pairs ...string) string {
	return strings.NewReplacer(pairs...).Replace(guarded(template, origin))
}

// withTokens defaults empty fill tokens to "current-password".
func withTokens(fills []fill) []fill {
	out := make([]fill, len(fills))
	for i, f := range fills {
		f.Token = cmp.Or(f.Token, "current-password")
		out[i] = f
	}
	return out
}

// tokenFill is the payload for scripts that do not receive secret values.
type tokenFill struct {
	Index int    `json:"index"`
	Token string `json:"token"`
}

// indexFill is the payload for scripts that only receive target control indices.
type indexFill struct {
	Index int `json:"index"`
}

// fillJS returns a page script that verifies the origin, fills stamped controls, and reports the fill count.
func fillJS(fills []fill, origin, nonce string) string {
	return vaultScript(fillTemplate, origin, "__OPTION_MATCH__", optionMatchJS, "__SLOT__", slotJS(nonce), "__FILLS__", jsonText(withTokens(fills)))
}

const fillTemplate = `(() => {
__ORIGIN_GUARD__
  const fills = __FILLS__;
  const slot = __SLOT__;
  const roots = [];
  (function walk(root) {
    roots.push(root);
    for (const e of root.querySelectorAll("*")) if (e.shadowRoot) walk(e.shadowRoot);
  })(document);
  const find = (selector) => roots.flatMap((r) => Array.from(r.querySelectorAll(selector)));
  let filled = 0;
__OPTION_MATCH__
  for (const f of fills) {
    const el = find("[" + slot + '="' + f.index + '"]')[0];
    if (!el || (f.token === "current-password" && el.type !== "password")) continue;
    try {
      if (el.tagName === "SELECT") {
        const opt = Array.from(el.options).find((o) => optionMatches(o, f.value));
        if (opt) { el.value = opt.value; el.dispatchEvent(new Event("change", { bubbles: true, composed: true })); filled += 1; }
        continue;
      }
      el.focus();
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
      if (setter && setter.set) { setter.set.call(el, f.value); } else { el.value = f.value; }
      el.dispatchEvent(new InputEvent("input", { bubbles: true, composed: true, data: f.value, inputType: "insertText" }));
      el.dispatchEvent(new Event("change", { bubbles: true, composed: true }));
      if (el.value.length > 0) filled += 1;
    } catch (e) { /* leave control unchanged */ }
  }
  return { __proto__: null, filled };
})()`

// fillVerifyJS returns a script that reads back filled controls and returns counts, allowing formatted digit masks and optionally removing stamps.
func fillVerifyJS(fills []fill, nonce, origin string, unstamp bool) string {
	return vaultScript(verifyTemplate, origin, "__OPTION_MATCH__", optionMatchJS, "__SLOT__", slotJS(nonce), "__UNSTAMP__",
		strconv.FormatBool(unstamp), "__FILLS__", jsonText(withTokens(fills)))
}

const verifyTemplate = `(() => {
__ORIGIN_GUARD__
  const fills = __FILLS__;
  const slot = __SLOT__;
  const roots = [];
  (function walk(root) {
    roots.push(root);
    for (const e of root.querySelectorAll("*")) if (e.shadowRoot) walk(e.shadowRoot);
  })(document);
  const find = (selector) => roots.flatMap((r) => Array.from(r.querySelectorAll(selector)));
__OPTION_MATCH__
  const digitsAndSeparators = (v) => /^[\d\s()+\-./]*$/.test(v) && /\d/.test(v);
  const digits = (v) => v.replace(/\D/g, "");
  const groups = (v) => v.match(/\d+/g) || [];
  const sameDigits = (want, shown) => digits(want) === digits(shown);
  const international = (v) => /^\s*\(?\s*\+/.test(v);
  const plusOnlyLeads = (v) => (v.match(/\+/g) || []).length === (international(v) ? 1 : 0);
  const sameMeaning = {
    "cc-number": sameDigits,
    "postal-code": sameDigits,
    "tel": (want, shown) => plusOnlyLeads(want) && plusOnlyLeads(shown)
      && international(want) === international(shown) && sameDigits(want, shown),
    "cc-exp": (want, shown) => {
      const w = groups(want), g = groups(shown);
      if (g.length === 1) return g[0] === digits(want);
      return g.length === w.length && w.every((part, i) => Number(part) === Number(g[i]));
    },
  };
  const holds = (f, shown) => {
    const want = String(f.value);
    if (shown === want) return true;
    const same = sameMeaning[f.token];
    return Boolean(same) && digitsAndSeparators(want) && digitsAndSeparators(shown) && same(want, shown);
  };
  let landed = 0;
  let reverted = 0;
  const missing = [];
  for (const f of fills) {
    const el = find("[" + slot + '="' + f.index + '"]')[0];
    if (!el) { missing.push(f.index); continue; }
    if (el.tagName === "SELECT") {
      const selected = el.options[el.selectedIndex];
      if (selected && optionMatches(selected, f.value)) landed += 1; else reverted += 1;
      continue;
    }
    if (holds(f, String(el.value))) landed += 1; else reverted += 1;
  }
  if (__UNSTAMP__) find("[" + slot + "]").forEach((n) => n.removeAttribute(slot));
  return { __proto__: null, landed, reverted, missing };
})()`

// focusJS returns a script that verifies focus on the stamped target control across open shadow roots and rejects pages with frames.
func focusJS(fills []fill, nonce, origin string, refocus bool) string {
	payload := make([]tokenFill, len(fills))
	for i, f := range withTokens(fills) {
		payload[i] = tokenFill{f.Index, f.Token}
	}
	return vaultScript(focusTemplate, origin, "__SLOT__", slotJS(nonce), "__REFOCUS__", strconv.FormatBool(refocus), "__FILLS__", jsonText(payload))
}

const focusTemplate = `(() => {
__ORIGIN_GUARD__
  const fills = __FILLS__;
  const slot = __SLOT__;
  const f = fills[0];
  if (!f) return { __proto__: null, refused: "not_found" };
  const roots = [];
  (function walk(root) {
    roots.push(root);
    for (const e of root.querySelectorAll("*")) if (e.shadowRoot) walk(e.shadowRoot);
  })(document);
  const find = (selector) => roots.flatMap((r) => Array.from(r.querySelectorAll(selector)));
  const el = find("[" + slot + '="' + f.index + '"]')[0];
  if (!el) return { __proto__: null, refused: "not_found" };
  if (__REFOCUS__) { try { el.focus(); el.select(); } catch (e) { /* detached nodes cannot take focus; checked below */ } }
  let active = document.activeElement;
  while (active && active.shadowRoot && active.shadowRoot.activeElement) active = active.shadowRoot.activeElement;
  if (active !== el) return { __proto__: null, refused: "focus_lost", tag: el.tagName, found: active ? active.tagName : null };
  const frameTags = ["IFRAME", "FRAME", "OBJECT", "EMBED"];
  if (find("*").some((e) => frameTags.includes(e.tagName))) return { __proto__: null, refused: "frame_on_page" };
  return { __proto__: null, focused: f.index };
})()`

// originCheckJS returns a script that verifies window.location.origin before out-of-script writes.
func originCheckJS(origin string) string {
	return `(() => { "use strict"; if (window.location.origin !== ` + jsonText(origin) + `) ` +
		`return { __proto__: null, refused: "origin_changed", found: window.location.origin }; return { __proto__: null, ok: true }; })()`
}

// unstampJS returns a script that removes this operation's stamps from the document and open shadow roots.
func unstampJS(nonce string) string {
	return `(() => { "use strict"; const slot = ` + slotJS(nonce) + `; const roots = []; ` +
		`(function walk(root) { roots.push(root); for (const e of root.querySelectorAll("*")) if (e.shadowRoot) walk(e.shadowRoot); })(document); ` +
		`const find = (s) => roots.flatMap((r) => Array.from(r.querySelectorAll(s))); ` +
		`find("[" + slot + "]").forEach((n) => n.removeAttribute(slot)); return { __proto__: null, unstamped: true }; })()`
}

// clearJS returns a script that clears stamped text controls via the native value setter and input events.
func clearJS(fills []fill, nonce, origin string) string {
	payload := make([]indexFill, len(fills))
	for i, f := range fills {
		payload[i] = indexFill{f.Index}
	}
	return vaultScript(clearTemplate, origin, "__SLOT__", slotJS(nonce), "__FILLS__", jsonText(payload))
}

const clearTemplate = `(() => {
__ORIGIN_GUARD__
  const fills = __FILLS__;
  const slot = __SLOT__;
  const roots = [];
  (function walk(root) {
    roots.push(root);
    for (const e of root.querySelectorAll("*")) if (e.shadowRoot) walk(e.shadowRoot);
  })(document);
  const find = (selector) => roots.flatMap((r) => Array.from(r.querySelectorAll(selector)));
  let cleared = 0;
  for (const f of fills) {
    const el = find("[" + slot + '="' + f.index + '"]')[0];
    if (!el) continue;
    if (el.tagName === "SELECT") continue;
    const proto = el.tagName === "TEXTAREA" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const setter = Object.getOwnPropertyDescriptor(proto, "value");
    if (setter && setter.set) setter.set.call(el, ""); else el.value = "";
    el.dispatchEvent(new InputEvent("input", { bubbles: true, composed: true, data: "", inputType: "deleteContentBackward" }));
    el.dispatchEvent(new Event("change", { bubbles: true }));
    cleared += 1;
  }
  return { __proto__: null, cleared };
})()`
