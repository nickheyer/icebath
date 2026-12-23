package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// evalFailed marks a page-holder secret script exception without leaking page data.
const evalFailed = "icebath_vault_eval_failed"

func vaultFail(pairs ...any) map[string]any {
	out := map[string]any{"success": false}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i].(string)] = pairs[i+1]
	}
	return out
}

// vaultJSON serializes a browser_vault tool result with important fields ordered first.
func vaultJSON(result map[string]any) string {
	return orderedJSON(result, "success", "error_type", "error", "handle", "backend", "display_name", "already_unlocked", "kind", "items", "locked",
		"errors", "hint", "filled_fields", "origin", "identifier", "identifier_type", "identifier_filled", "fill", "source", "fields", "next")
}

// pin identifies the checked page channel: either a page holder name or a supervisor page session.
type pin struct {
	holder, session string
}

// checked pairs a verified page origin with the channel used to read it.
type checked struct {
	origin string
	pin    pin
}

// vaultCall executes a browser_vault operation against the task's page holder or supervisor session.
type vaultCall struct {
	r    *registrant
	ctx  context.Context
	call *tools.Call
	cfg  *config.Config
	task string
	pin  *pin
}

func (v *vaultCall) holder() *pageHolder {
	if p := v.r.browser.Holder(v.cfg, v.task); p != nil {
		return &pageHolder{id: p.Name, name: p.Title, evaluate: p.Evaluate}
	}
	return nil
}

type pageHolder struct {
	id, name string
	evaluate func(ctx context.Context, cfg *config.Config, task, script string, secret bool) (any, error)
}

// movedText is returned when the browser tab or connection changes after origin verification.
const movedText = "The browser moved to another tab or is reconnecting since the page origin was checked. Nothing was written. Retry in a moment."

// movedWhileTyping is returned when the tab or connection changes during trusted typing.
const movedWhileTyping = "The browser moved to another tab or is reconnecting since the page origin was checked. Nothing further was typed. " +
	"Retry in a moment."

func movedRefusal() map[string]any {
	return vaultFail("error_type", "supervisor_required", "error", movedText)
}

// channel returns the active page holder or pinned supervisor session, failing if the channel changed since pinTo.
func (v *vaultCall) channel() (*pageHolder, string, map[string]any) {
	p := v.holder()
	if v.pin == nil {
		return p, "", nil
	}
	if p != nil && p.id != v.pin.holder || p == nil && v.pin.holder != "" {
		return nil, "", movedRefusal()
	}
	if p == nil && v.pin.session == "" && v.supervisor() != nil {
		return nil, "", movedRefusal()
	}
	return p, v.pin.session, nil
}

// holds reports whether the supervisor still owns the checked session (or both are empty).
func (v *vaultCall) holds(session string) bool {
	s := v.supervisor()
	if s == nil {
		return session == ""
	}
	return session != "" && s.current() == session
}

// pinTo locks subsequent scripts to page's channel and returns a release function and optional refusal.
func (v *vaultCall) pinTo(page *checked) (release func(), refusal map[string]any) {
	current := v.holder()
	left := false
	switch {
	case current != nil:
		left = current.id != page.pin.holder
	case page.pin.holder != "":
		left = true
	default:
		left = !v.holds(page.pin.session)
	}
	saved := v.pin
	v.pin = &page.pin
	release = func() { v.pin = saved }
	if left {
		return release, movedRefusal()
	}
	return release, nil
}

// leaseRefusal checks the Bot Desktop human-control lease before every secret write.
func (v *vaultCall) leaseRefusal() map[string]any {
	if !v.r.sharesScreen(v.ctx, v.cfg, v.r.sessionFor(v.task)) {
		return nil
	}
	if _, err := v.r.desktop.Admit(v.cfg); err != nil {
		return vaultFail("error_type", "human_has_control", "error", err.Error())
	}
	return nil
}

// channelRefusal converts a moved-channel or human-takeover script error into a fixed refusal payload.
func channelRefusal(failure map[string]any) map[string]any {
	if failure == nil || failure["success"] == true {
		return nil
	}
	switch failure["error_type"] {
	case "supervisor_required":
		return vaultFail("error_type", "supervisor_required", "filled_fields", 0, "error", movedText)
	case "human_has_control":
		return vaultFail("error_type", "human_has_control", "filled_fields", 0, "error", text(failure["error"]))
	}
	return nil
}

// holderEval executes expression on a page holder, suppressing page error details when secret is true.
func (v *vaultCall) holderEval(p *pageHolder, expression string, secret bool) map[string]any {
	if secret {
		expression = `(() => { "use strict"; try { return (` + expression + `); } catch (_) { return { __proto__: null, ` + evalFailed +
			`: true }; } })()`
	}
	result, err := func() (result any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		return p.evaluate(v.ctx, v.cfg, v.task, expression, secret)
	}()
	if err != nil {
		detail := ""
		if !secret {
			detail = ": " + err.Error()
		}
		return vaultFail("error_type", "eval_failed", "error", "The "+p.name+" browser could not run the vault script"+detail)
	}
	if secret {
		if parsed, ok := decodeJSON(result).(map[string]any); ok && len(parsed) == 1 && parsed[evalFailed] == true {
			return vaultFail("error_type", "eval_failed", "error", "The "+p.name+" browser could not run the vault script")
		}
	}
	return map[string]any{"success": true, "result": result}
}

// supervisor returns the task's active supervisor, starting one on the session endpoint if available.
func (v *vaultCall) supervisor() *supervisor {
	if s := v.r.supervisors.get(v.task); s != nil {
		return s
	}
	s := v.r.sessionFor(v.task)
	if s == nil || s.cdp == "" {
		return nil
	}
	local := s.features["local"]
	sup, err := v.r.supervisors.ensure(v.cfg, v.task, resolveCDP(v.ctx, v.cfg.Getenv, s.cdp, v.r.sayer(v.cfg)), v.r.sayer(v.cfg),
		v.r.navChecker(v.cfg, local), local)
	if err != nil {
		return nil
	}
	return sup
}

// eval runs a non-secret script on the page holder or supervisor without awaiting promises.
func (v *vaultCall) eval(expression string) map[string]any {
	p, session, refusal := v.channel()
	if refusal != nil {
		return refusal
	}
	if p != nil {
		return v.holderEval(p, expression, false)
	}
	s := v.supervisor()
	if s == nil {
		return vaultFail("error", "no supervised browser session for this task. Open the page with browser_exec first")
	}
	got := s.evaluate(expression, true, false, 10*time.Second, session)
	if got["ok"] == true {
		return map[string]any{"success": true, "result": got["result"], "session": got["session"], "document": got["document"]}
	}
	return vaultFail("error", cmp.Or(text(got["error"]), "evaluate failed"))
}

// evalSecret runs a secret-bearing script on the supervisor or page holder after checking the desktop lease.
func (v *vaultCall) evalSecret(expression string) map[string]any {
	p, session, refusal := v.channel()
	if refusal != nil {
		return refusal
	}
	var s *supervisor
	if p == nil {
		s = v.supervisor()
	}
	if p == nil && s == nil {
		return vaultFail("error_type", "supervisor_required", "error", "Vault fill requires the supervised browser session (direct CDP WebSocket), "+
			"and this task does not have that session. Open the page with browser_exec and retry.")
	}
	if taken := v.leaseRefusal(); taken != nil {
		return taken
	}
	if p != nil {
		return v.holderEval(p, expression, true)
	}
	got := s.evaluate(expression, true, false, 10*time.Second, session)
	if got["ok"] == true {
		return map[string]any{"success": true, "result": got["result"], "document": got["document"]}
	}
	kind := "eval_failed"
	if strings.Contains(strings.ToLower(text(got["error"])), "supervisor") || got["code"] == "session_changed" {
		kind = "supervisor_required"
	}
	return vaultFail("error_type", kind, "error", cmp.Or(text(got["error"]), "eval failed"))
}

// verdict decodes the JSON object returned by a vault script, or returns nil.
func verdict(res map[string]any) map[string]any {
	if res["success"] != true {
		return nil
	}
	out, _ := decodeTwice(res["result"]).(map[string]any)
	return out
}

// integer extracts an exact integer from a decoded JSON value.
func integer(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

// documentOf extracts the supervisor document counter from a script result, or -1.
func documentOf(res map[string]any) int {
	if n, ok := integer(res["document"]); ok {
		return n
	}
	return -1
}

// decodeJSON unmarshals a JSON string if possible, otherwise returns raw.
func decodeJSON(raw any) any {
	s, ok := raw.(string)
	if !ok {
		return raw
	}
	var parsed any
	if json.Unmarshal([]byte(s), &parsed) != nil {
		return raw
	}
	return parsed
}

func decodeTwice(raw any) any {
	parsed := decodeJSON(raw)
	if _, ok := parsed.(string); ok {
		parsed = decodeJSON(parsed)
	}
	return parsed
}

// pageOrigin returns the normalized origin of the current page, or "".
func (v *vaultCall) pageOrigin() string {
	res := v.eval("window.location.href")
	if res["success"] != true {
		return ""
	}
	href := strings.Trim(strings.Trim(strings.TrimSpace(text(res["result"])), `"`), "'")
	if href == "" || href == "about:blank" {
		return ""
	}
	origin, err := vault.NormalizeOrigin(href)
	if err != nil {
		return ""
	}
	return origin
}

// deepProbe builds a selector check across document and open shadow roots, optionally filtering to visible elements.
func deepProbe(selector string, rendered bool) string {
	shown := "() => true"
	if rendered {
		shown = "(e) => { const st = getComputedStyle(e); return st.display !== 'none' && st.visibility !== 'hidden' && e.getClientRects().length !== 0; }"
	}
	return "((s, shown) => { const w = (r) => Array.from(r.querySelectorAll(s)).some(shown) || " +
		"Array.from(r.querySelectorAll('*')).some((e) => e.shadowRoot && w(e.shadowRoot)); return w(document); })(" + jsonText(selector) + ", " +
		shown + ")"
}

// tabProbes are the page scripts that detect a rendered form of each vault kind, built on first use. Escape 'p' in placeholder via CSS
// \70 to avoid matching raw attribute checks.
var tabProbes = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"login":   deepProbe("input[type=password]", true),
		"payment": deepProbe(`input[autocomplete^=cc-], [name*=card i], [\70 laceholder*=card i], [name*=cvc i], [name*=cvv i]`, true),
		"address": deepProbe("input[autocomplete^=address-], [autocomplete=postal-code], [name*=address i], [name*=zip i], [name*=postal i]", true),
		"otp": deepProbe("input[autocomplete=one-time-code], input[name*=otp i], input[name*=code i], input[id*=otp i], input[id*=code i], "+
			"input[name*=totp i], input[aria-label*=code i]", true),
	}
})

// frameProbe detects any frame element on the page so trusted keystrokes fall back to stamped script writes, built on first use.
var frameProbe = sync.OnceValue(func() string { return deepProbe("iframe, frame, object, embed", false) })

// focus switches the supervisor to the open tab on one of origins that holds a kind form; the tab browser_exec drives wins over every
// other on any of them. A page holder's current page is the tab the agent drove, so there is nothing to focus.
func (v *vaultCall) focus(origins []string, kind string) *checked {
	if v.holder() != nil {
		return nil
	}
	s := v.supervisor()
	if s == nil {
		return nil
	}
	focused := s.focus(origins, tabProbes()[kind], 10*time.Second)
	if focused["ok"] != true {
		return nil
	}
	origin := text(focused["url"])
	if len(origins) == 1 {
		origin = cmp.Or(origins[0], origin)
	} else if norm, err := vault.NormalizeOrigin(origin); err == nil {
		origin = norm
	}
	return &checked{origin: origin, pin: pin{session: text(focused["session"])}}
}

// pageCheck reads the current page origin and channel atomically.
func (v *vaultCall) pageCheck() *checked {
	at := pin{}
	if p := v.holder(); p != nil {
		at.holder = p.id
	} else if s := v.supervisor(); s != nil {
		at.session = s.current()
	}
	saved := v.pin
	v.pin = &at
	origin := v.pageOrigin()
	v.pin = saved
	if origin == "" {
		return nil
	}
	return &checked{origin: origin, pin: at}
}

// unreadable formats an origin-read failure with engine/CDP diagnostics when applicable.
func (v *vaultCall) unreadable(fallback string) map[string]any {
	if v.holder() == nil {
		if s := v.r.sessionFor(v.task); s != nil {
			if s.features["lightpanda"] {
				return vaultFail("error_type", "engine_unsupported", "error", "browser_vault cannot read or fill pages on the Lightpanda engine. Set "+
					browserconfig.Engine+" to Chromium to use saved logins.")
			}
			if v.supervisor() == nil {
				return vaultFail("error_type", "supervisor_required", "error", "browser_vault requires a browser reachable over CDP, and this "+
					"session's browser has no DevTools address (for example, a cloud browser without CDP). Use the local browser, /browser "+
					"connect, or a browser service with a CDP endpoint.")
			}
		}
	}
	return vaultFail("error", fallback)
}

// origins returns all allowed origins for item.
func origins(item *vault.Item) []string {
	if len(item.Origins) > 0 {
		return slices.Clone(item.Origins)
	}
	if item.Origin != "" {
		return []string{item.Origin}
	}
	return nil
}

// bound verifies that the target page origin matches item's allowed origins.
func (v *vaultCall) bound(item *vault.Item, kind string) (*checked, map[string]any) {
	allowed := origins(item)
	if len(allowed) == 0 {
		return nil, vaultFail("error_type", "no_origin", "error", fmt.Sprintf("Vault item %s has no bound origin, and %s items are filled only on "+
			"their saved site.", pyQuote(item.ID), item.Kind))
	}
	// One focus over every saved origin, so the tab browser_exec drives wins on whichever of them it is on.
	page := v.focus(allowed, kind)
	if page == nil {
		page = v.pageCheck()
	}
	if page == nil {
		return nil, v.unreadable("Could not determine the current page origin. Navigate to the login page first.")
	}
	if !slices.Contains(allowed, page.origin) {
		noun := "origin"
		if len(allowed) > 1 {
			noun = strs.Plural(noun)
		}
		return nil, vaultFail("error_type", "origin_mismatch", "error", "Refused: current page origin ("+page.origin+") does not match the vault "+
			"item's bound "+noun+" ("+strings.Join(allowed, ", ")+"). Vault fills only run on the credential's exact saved "+noun+".")
	}
	return page, nil
}

// canAsk reports whether interactive clarification prompts are supported in this session.
func (v *vaultCall) canAsk() bool { return v.call.Env.Clarify != nil }

// ask prompts the user with questions and returns submitted answers by question ID.
func (v *vaultCall) ask(questions ...tools.Question) (map[string]string, bool) {
	reply, err := v.call.Env.Clarify(v.ctx, questions)
	if err != nil || reply.Outcome != tools.Submitted {
		return nil, false
	}
	out := map[string]string{}
	for _, q := range questions {
		if values := reply.Answers[q.ID]; len(values) > 0 {
			out[q.ID] = values[0]
		}
	}
	return out, true
}

// list returns available vault handles and locked backend entries.
func (v *vaultCall) list() string {
	items, locked, failures := []any{}, []any{}, []any{}
	for _, login := range v.r.vault.Logins(v.cfg) {
		if login.NeedsUnlock() && !login.Unlocked() {
			unlock := "unavailable_in_this_session"
			if v.canAsk() {
				unlock = "browser_vault action=unlock"
			}
			locked = append(locked, orderedMap{{"backend", login.Name}, {"display_name", login.Title}, {"unlock", unlock}})
			continue
		}
		got, err := login.Items(v.ctx)
		if err != nil {
			failures = append(failures, orderedMap{{"backend", login.Name}, {"display_name", login.Title}, {"error", err.Error()}})
			continue
		}
		for _, item := range got {
			entry := orderedMap{{"handle", item.ID}, {"backend", login.Name}, {"label", item.Label}, {"kind", item.Kind}, {"origin", strs.Nullable(item.Origin)},
				{"available", item.Kind == "login" || item.Origin != ""}}
			if len(item.Origins) > 1 {
				entry = append(entry, pair{"allowed_origins", item.Origins})
			}
			if item.OTP {
				entry = append(entry, pair{"two_factor", "automatic"})
			} else if login.NeedsUnlock() {
				entry = append(entry, pair{"two_factor", "automatic if the manager stores a TOTP seed, otherwise the user is asked"})
			}
			if item.Identifier != "" {
				entry = append(entry, pair{"identifier", item.Identifier}, pair{"identifier_type", item.IdentifierType})
			}
			items = append(items, entry)
		}
	}
	out := map[string]any{"success": true, "items": items}
	if len(items) == 0 {
		out["hint"] = "No saved logins. On a login page, call browser_vault action=save_login to ask the user to save one. Never type a password " +
			"yourself or ask for one in chat, even if it is shown on the page."
	}
	if len(locked) > 0 {
		out["locked"] = locked
	}
	if len(failures) > 0 {
		out["errors"] = failures
	}
	return vaultJSON(out)
}

// unlock prompts the user for a password manager master password.
func (v *vaultCall) unlock(name string) string {
	var login *vault.Login
	for _, l := range v.r.vault.Logins(v.cfg) {
		if l.Name == name && l.NeedsUnlock() {
			login = &l
			break
		}
	}
	if login == nil {
		return vaultJSON(vaultFail("error", "No unlockable vault backend named "+pyQuote(name)+"."))
	}
	if login.Unlocked() {
		v.call.Starting(v.ctx)
		return vaultJSON(map[string]any{"success": true, "backend": login.Name, "display_name": login.Title, "already_unlocked": true})
	}
	if !v.canAsk() {
		return vaultJSON(vaultFail("error_type", "unlock_unavailable", "error", login.Title+" is locked and this session cannot prompt for the master "+
			"password (headless/cron/API). Unlock it from an interactive Icebath session first."))
	}
	answers, ok := v.ask(tools.Question{ID: "master", Text: "The " + login.Title + " master password, to unlock it for this session. The agent " +
		"never sees it.", Secret: true})
	master := answers["master"]
	if !ok || master == "" {
		return vaultJSON(vaultFail("error_type", "unlock_cancelled", "error", "The user declined to unlock "+login.Title+"."))
	}
	v.call.Starting(v.ctx)
	err := login.Unlock(v.ctx, master, v.call.SessionID)
	clear(answers)
	if err != nil {
		return vaultJSON(vaultFail("error_type", "unlock_failed", "error", err.Error()))
	}
	return vaultJSON(map[string]any{"success": true, "backend": login.Name, "display_name": login.Title})
}

func host(origin string) string {
	if _, h, found := strings.Cut(origin, "://"); found {
		return h
	}
	return origin
}

// saveLogin prompts the user to save a login for the current page origin and fills it.
func (v *vaultCall) saveLogin(label string) string {
	v.focus([]string{""}, "login")
	origin := v.pageOrigin()
	if origin == "" {
		return vaultJSON(v.unreadable("Open the site's login page first, because the login is saved for that page's origin."))
	}
	if !v.canAsk() {
		return vaultJSON(vaultFail("error_type", "prompt_unavailable", "error", "This session cannot ask the user for a login (headless/cron/API). "+
			"Ask them to add the login for "+origin+" in /vault."))
	}
	site := cmp.Or(strings.TrimSpace(label), host(origin))
	answers, ok := v.ask(
		tools.Question{ID: "identifier", Text: "The email, phone number or username you sign in to " + host(origin) + " with. Leave it empty to " +
			"save nothing."},
		tools.Question{ID: "password", Text: "Your password at " + host(origin) + ". It is saved in the vault for " + origin + ", and the agent " +
			"never sees it.", Secret: true})
	if !ok || answers["password"] == "" || answers["identifier"] == "" {
		clear(answers)
		return vaultJSON(vaultFail("error_type", "save_declined", "error", "The user chose not to save a login for this site. Do not ask again this turn."))
	}
	identifier := strings.TrimSpace(answers["identifier"])
	kind := "username"
	if strings.Contains(identifier, "@") {
		kind = "email"
	} else if looksLikePhone(identifier) {
		kind = "phone"
	}
	v.call.Starting(v.ctx)
	item, err := v.r.vault.Store(v.cfg).Add("login", site, origin, map[string]string{"identifier_type": kind, "identifier": identifier,
		"password": answers["password"]})
	clear(answers)
	if err != nil {
		return vaultJSON(vaultFail("error_type", "save_failed", "error", err.Error()))
	}
	var filled map[string]any
	json.Unmarshal([]byte(v.fill(item.ID)), &filled)
	next := text(filled["next"])
	if next == "" {
		next = "The login is saved but the fill did not land (see fill). Call browser_vault action=fill with this handle once the form is ready."
	}
	return orderedJSON(map[string]any{"success": true, "handle": item.ID, "origin": origin, "identifier": identifier, "identifier_type": kind,
		"fill": filled, "next": next}, "success", "handle", "origin", "identifier", "identifier_type", "fill", "next")
}

// phoneShape matches phone-number digit and separator characters.
var phoneShape = lazyRegexp(`^(?:\(\s*)?\+?[\p{Nd}\s().-]+$`)

// looksLikePhone reports whether identifier resembles a phone number with at least seven digits.
func looksLikePhone(identifier string) bool {
	digits := 0
	for _, r := range identifier {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	return digits >= 7 && phoneShape().MatchString(identifier)
}

// controls parses inspected control objects from raw script output.
func controls(raw any) ([]control, error) {
	if !config.Truthy(raw) {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		switch raw.(type) {
		case map[string]any, string:
			return nil, nil
		}
		return nil, fmt.Errorf("'%T' object is not iterable", raw)
	}
	var out []control
	for _, entry := range list {
		if obj, ok := entry.(map[string]any); ok {
			c, err := controlOf(obj)
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// saved fetches the vault backend and item for handle without prompting to unlock.
func (v *vaultCall) saved(handle string) (vault.Login, *vault.Item, error) {
	if handle == "" {
		return vault.Login{}, nil, nil
	}
	login, ok := v.r.vault.Login(v.cfg, handle)
	if !ok {
		return vault.Login{}, nil, nil
	}
	if login.NeedsUnlock() && !login.Unlocked() {
		return login, nil, nil
	}
	item, err := login.Item(v.ctx, handle)
	var locked *vault.Locked
	if errors.As(err, &locked) {
		return login, nil, nil
	}
	return login, item, err
}

// enterCode fills a one-time code from a saved TOTP secret or an interactive user prompt.
func (v *vaultCall) enterCode(handle string) string {
	login, item, err := v.saved(handle)
	if err != nil {
		return vaultJSON(vaultFail("error_type", "backend_unavailable", "error", err.Error()))
	}
	var page *checked
	if item != nil {
		bound, refusal := v.bound(item, "otp")
		if refusal != nil {
			if refusal["error_type"] == "origin_mismatch" {
				refusal["next"] = "If this page asks for a different account's code, call enter_code without a handle so the user is asked."
			}
			return vaultJSON(refusal)
		}
		page = bound
	} else {
		v.focus([]string{""}, "otp")
		if page = v.pageCheck(); page == nil {
			return vaultJSON(v.unreadable("No page with a code field is open."))
		}
	}
	release, refusal := v.pinTo(page)
	defer release()
	if refusal != nil {
		return vaultJSON(refusal)
	}
	nonce := strs.Random(8)
	defer v.eval(unstampJS(nonce))
	return v.codeOnPage(login, handle, item, page.origin, nonce)
}

// codeOnPage inspects the page for code inputs and writes the TOTP or user-entered code.
func (v *vaultCall) codeOnPage(login vault.Login, handle string, item *vault.Item, origin, nonce string) string {
	site := host(origin)
	inspect := v.eval(inspectionJS(nonce))
	var raw any
	if inspect["success"] == true {
		raw = decodeTwice(inspect["result"])
	}
	found, err := controls(raw)
	if err != nil {
		return tools.ErrorResult(err)
	}
	codes := classifyCodes(found)
	if len(codes) == 0 {
		return vaultJSON(vaultFail("error_type", "no_code_field", "error", "No one-time-code field on the current page. If the site wants a passkey, "+
			"hardware key or an approval tap in an app, tell the user to complete it on their device and wait for the page to move on."))
	}
	// Every path that enters a code goes through write, which reports the start once the code is known, after any question for it.
	write := func(code, source string) string {
		v.call.Starting(v.ctx)
		redact.Fill(v.cfg.Profile(), code)
		secret := map[string]string{"code": code}
		defer clear(secret)
		fills := codeFills(codes, code)
		written := v.jsWrite(fills, origin, nonce, secret)
		if written["success"] != true {
			if written["error_type"] == "origin_changed" {
				written["error"] = "The page navigated before the code could be entered. Nothing was written."
			}
			return vaultJSON(written)
		}
		checked, onward := v.settle(fills, nonce, origin, documentOf(written), true)
		if onward {
			return vaultJSON(map[string]any{"success": true, "filled_fields": written["filled"], "origin": origin, "source": source,
				"next": "The page navigated after entering the code (as some sites auto-submit on the last digit). Check the new page before continuing."})
		}
		if checked["success"] != true {
			return vaultJSON(checked)
		}
		return vaultJSON(map[string]any{"success": true, "filled_fields": checked["landed"], "origin": origin, "source": source,
			"next": "Submit the form (many sites auto-submit when the last digit lands)."})
	}
	if item != nil {
		if written, ok := v.backendCode(login, handle, item, origin, write); ok {
			return written
		}
	}
	// A private prompt offered for this session (a chat card only the turn's author can answer, or a connected client) keeps the code
	// out of chat history; when none can be shown the code is asked through the session's own prompt.
	if broker := v.r.browser.Codes(); v.call.SessionID != "" && broker.Offered(v.cfg.Profile(), v.call.SessionID) {
		code, err := broker.Ask(v.ctx, v.cfg.Profile(), v.call.SessionID, site, "")
		switch {
		case err == nil:
			if code = cleanCode(code); code == "" {
				return vaultJSON(vaultFail("error_type", "code_declined", "error", "The user did not enter a code. Do not ask again this turn."))
			}
			return write(code, "user")
		case errors.Is(err, browser.ErrNoCode):
			return promptUnavailable("one-time-code", "enter the code on the page themselves, or save an authenticator key for this login")
		}
	}
	if !v.canAsk() {
		return vaultJSON(vaultFail("error_type", "prompt_unavailable", "error", site+" asks for a one-time code and this session cannot ask the user "+
			"(headless/cron/API). Save an authenticator key for this login so codes can be generated automatically."))
	}
	answers, ok := v.ask(tools.Question{ID: "code", Text: site + " asks for a one-time code. Enter it here, and the agent never sees it.", Secret: true})
	code := cleanCode(answers["code"])
	clear(answers)
	if !ok || code == "" {
		return vaultJSON(vaultFail("error_type", "code_declined", "error", "The user did not enter a code. Do not ask again this turn."))
	}
	return write(code, "user")
}

func lockedAgain(login vault.Login) string {
	return vaultJSON(vaultFail("error_type", "unlock_required", "error", login.Title+" locked again. Call browser_vault action=unlock."))
}

// fill fills the current page from a vault item handle. Unlocking the item's password manager first reports the start inside unlock,
// once the master password is entered, and a fill that unlocks nothing reports it after the card question.
func (v *vaultCall) fill(handle string) string {
	login, ok := v.r.vault.Login(v.cfg, handle)
	if ok && login.NeedsUnlock() && !login.Unlocked() {
		var unlocked map[string]any
		json.Unmarshal([]byte(v.unlock(login.Name)), &unlocked)
		if unlocked["success"] != true {
			return vaultJSON(unlocked)
		}
	}
	var item *vault.Item
	if ok {
		var err error
		item, err = login.Item(v.ctx, handle)
		var locked *vault.Locked
		if errors.As(err, &locked) {
			return lockedAgain(login)
		}
		if err != nil {
			return vaultJSON(vaultFail("error_type", "backend_unavailable", "error", err.Error()))
		}
	}
	if item == nil {
		return vaultJSON(vaultFail("error", "No vault item with handle "+pyQuote(handle)+". Use browser_vault action=list. The user saves a login in "+
			"/vault."))
	}
	page, refusal := v.bound(item, item.Kind)
	if refusal != nil {
		return vaultJSON(refusal)
	}
	if item.Kind == "payment" && !v.confirmPayment(item.Label, page.origin) {
		return vaultJSON(vaultFail("error_type", "payment_declined", "error", "The user did not confirm filling this payment card. Do not retry. Ask "+
			"them instead."))
	}
	v.call.Starting(v.ctx)
	// The origin pre-check above ran before the user was asked to confirm a card and before the backend's fill window opened. Inside the
	// window a backend that holds one has the item read again, so the origins checked and the secret resolved come from one snapshot.
	out, err := v.window(login, func(held bool) string {
		release, refusal := v.pinTo(page)
		defer release()
		if refusal != nil {
			return vaultJSON(refusal)
		}
		if held {
			if refusal := v.rebound(login, handle, item, page.origin); refusal != nil {
				return vaultJSON(refusal)
			}
		}
		nonce := strs.Random(8)
		defer v.eval(unstampJS(nonce))
		return v.fillBound(login, handle, item, page.origin, nonce)
	})
	if out == "" && err != nil {
		if _, locked := errors.AsType[*vault.Locked](err); locked {
			return lockedAgain(login)
		}
		return vaultJSON(vaultFail("error_type", "backend_unavailable", "error", err.Error()))
	}
	return out
}

// window runs work inside login's fill window, where the backend keeps one snapshot of its items (a lock, a frozen listing or a manager
// session); held reports whether a window is open. err is the window failing to open, and out is then empty because work never ran. A
// window that fails to close after work ran leaves work's result standing (a value already written to the page stays written), and the
// failure is logged.
func (v *vaultCall) window(login vault.Login, work func(held bool) string) (out string, err error) {
	err = login.Fill(v.ctx, func(_ context.Context, held bool) error {
		out = work(held)
		return nil
	})
	if err != nil && out != "" {
		log.Warn().Str("backend", login.Name).Err(err).Msg("Password manager fill window did not close")
		return out, nil
	}
	return out, err
}

// rebound reads item again inside a backend's fill window and refuses the fill when it no longer binds origin, before any secret is
// resolved.
func (v *vaultCall) rebound(login vault.Login, handle string, item *vault.Item, origin string) map[string]any {
	fresh, err := login.Item(v.ctx, handle)
	if err != nil {
		if _, locked := errors.AsType[*vault.Locked](err); locked {
			return vaultFail("error_type", "unlock_required", "error", login.Title+" locked again. Call browser_vault action=unlock.")
		}
		return vaultFail("error_type", "backend_unavailable", "error", err.Error())
	}
	if fresh != nil && fresh.Kind == item.Kind && slices.Contains(origins(fresh), origin) {
		return nil
	}
	return vaultFail("error_type", "origin_mismatch", "error", "Refused: the saved item changed before the fill and no longer binds "+origin+
		". Nothing was resolved or written.")
}

// backendCode mints the backend's one-time code for handle and writes it, both inside the backend's fill window as a password fill is.
// The caller has already checked origin against item. ok is false when the backend has no code or failed to give one, so the user is
// asked instead; a window that fails to close leaves a code already written standing.
func (v *vaultCall) backendCode(login vault.Login, handle string, item *vault.Item, origin string, write func(code, source string) string) (
	string, bool) {
	out, _ := v.window(login, func(held bool) string {
		if held {
			if refusal := v.rebound(login, handle, item, origin); refusal != nil {
				return vaultJSON(refusal)
			}
		}
		code, ok, err := login.OTP(v.ctx, handle)
		if err != nil || !ok || code == "" {
			return ""
		}
		return write(code, login.Name)
	})
	return out, out != ""
}

// promptUnavailable reports that no surface answered a vault prompt. That is not a user decline, so the agent is never told the user
// declined or not to ask again.
func promptUnavailable(kind, fallback string) string {
	return vaultJSON(vaultFail("error_type", "prompt_unavailable", "error", "No client answered the "+kind+" prompt (none is attached, it "+
		"cannot show the prompt, or nobody responded in time). Tell the user to "+fallback+"."))
}

// cleanCode drops the spaces and dashes people type inside one-time codes.
func cleanCode(code string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), " ", ""), "-", "")
}

// fillBound inspects page inputs, resolves the item secret, writes the fields, and verifies persistence.
func (v *vaultCall) fillBound(login vault.Login, handle string, item *vault.Item, page, nonce string) string {
	inspect := v.eval(inspectionJS(nonce))
	if inspect["success"] != true {
		return vaultJSON(vaultFail("error", "Could not inspect page inputs: "+cmp.Or(text(inspect["error"]), "eval failed")))
	}
	raw, isList := decodeTwice(inspect["result"]).([]any)
	if !isList {
		return vaultJSON(vaultFail("error", "Page input inspection did not find any usable controls."))
	}
	classify := classifyCheckout
	if item.Kind == "login" {
		classify = classifyLogin
	}
	var matched []classified
	// Record inspected element types so identifier fallback can pick an unclassified input.
	types := map[int]string{}
	for _, entry := range raw {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		c, err := controlOf(obj)
		if err != nil {
			return tools.ErrorResult(err)
		}
		types[c.Index] = c.Type
		if result := classify(c); result != nil {
			matched = append(matched, *result)
		}
	}
	if len(matched) == 0 {
		return vaultJSON(vaultFail("error", "No "+item.Kind+" form fields were found on the current page."))
	}
	var secret map[string]string
	var fills, identifier []fill
	var err error
	if item.Kind == "login" {
		var password string
		if password, err = login.Password(v.ctx, handle); err == nil {
			secret = map[string]string{"password": password}
			fills = passwordFill(matched, password)
			identifier = identifierFill(matched, raw, fills, item.Identifier, item.IdentifierType)
			fills = append(fills, identifier...)
		}
	} else if secret, err = login.Secret(v.ctx, handle); err == nil {
		fields := vault.AddressFields
		if item.Kind == "payment" {
			fields = vault.PaymentFields
		}
		fills = checkoutFills(matched, secret, fields)
	}
	var locked *vault.Locked
	if errors.As(err, &locked) {
		return lockedAgain(login)
	}
	if err != nil {
		return vaultJSON(vaultFail("error_type", "backend_unavailable", "error", vault.Scrub(err.Error(), secret)))
	}
	defer clear(secret)
	if len(fills) == 0 {
		return vaultJSON(vaultFail("error", "No fillable "+item.Kind+" field matched the saved item on this page."))
	}
	if item.Kind == "payment" {
		for _, value := range secret {
			redact.Fill(v.cfg.Profile(), value)
		}
	} else {
		redact.Fill(v.cfg.Profile(), secret["password"])
	}
	// Only login identifiers use trusted keystrokes; passwords, cards, and addresses use stamped script writes.
	var typed, scripted []fill
	for _, f := range fills {
		kind, inspected := types[f.Index]
		if inspected && kind != "select" && kind != "checkbox" && kind != "radio" && item.Kind == "login" && f.Token != "current-password" {
			typed = append(typed, f)
		} else {
			scripted = append(scripted, f)
		}
	}
	var s *supervisor
	if len(typed) > 0 {
		s = v.typist()
	}
	if s != nil {
		if result := v.trustedTyping(s, typed, scripted, page, nonce, secret); result["ok"] != true {
			delete(result, "ok")
			return vaultJSON(result)
		}
	} else if written := v.jsWrite(fills, page, nonce, secret); written["success"] != true {
		return vaultJSON(written)
	}
	checked := v.readBack(fills, nonce, page)
	if checked["success"] != true {
		return vaultJSON(checked)
	}
	out := map[string]any{"success": true, "filled_fields": checked["landed"], "backend": login.Name, "display_name": login.Title,
		"kind": item.Kind, "origin": page}
	if item.Kind == "login" {
		// Verification passed, so identifier_filled reflects whether an identifier fill was produced.
		out["identifier_filled"] = len(identifier) > 0
		out["next"] = loginNext(item, len(identifier) > 0)
	} else {
		tokens := make([]string, len(fills))
		for i, f := range fills {
			tokens[i] = f.Token
		}
		slices.Sort(tokens)
		out["fields"] = tokens
	}
	return vaultJSON(out)
}

// loginNext returns the follow-up instruction after a login fill succeeds.
func loginNext(item *vault.Item, identifierFilled bool) string {
	next := "Submit."
	if item.Identifier != "" && !identifierFilled {
		next = "Type the identifier into the username field if the form includes a username field, then submit."
	}
	next += " If the site then asks for a verification code, call browser_vault action=enter_code with this handle"
	if item.OTP {
		return next + " (a code will be generated automatically)."
	}
	return next + "."
}

// jsWrite executes fillJS and returns the written field count or a scrubbed error.
func (v *vaultCall) jsWrite(fills []fill, origin, nonce string, secret map[string]string) map[string]any {
	result, err := func() (result map[string]any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		return v.evalSecret(fillJS(fills, origin, nonce)), nil
	}()
	if err != nil {
		return vaultFail("error", vault.Scrub(err.Error(), secret))
	}
	if result["success"] != true {
		out := vaultFail("error", vault.Scrub(cmp.Or(text(result["error"]), "fill failed"), secret))
		if kind := result["error_type"]; config.Truthy(kind) {
			out["error_type"] = kind
		}
		return out
	}
	parsed := verdict(result)
	if parsed["refused"] == "origin_changed" {
		return vaultFail("error_type", "origin_changed", "error", "Refused: the page navigated away from the bound origin ("+origin+") before the "+
			"fill could run (now on "+cmp.Or(text(parsed["found"]), "unknown")+"). Nothing was written.")
	}
	if wrote, _ := integer(parsed["filled"]); wrote > 0 {
		return map[string]any{"success": true, "filled": wrote, "document": result["document"]}
	}
	return vaultFail("error_type", "fill_not_written", "filled_fields", 0, "error", "No field accepted the write, so nothing was filled on this page.")
}

// Read-back polling intervals to confirm framework-controlled inputs retain written values.
const (
	readEvery   = 10 * time.Millisecond
	readStable  = 200 * time.Millisecond
	readCeiling = 500 * time.Millisecond
)

// readBack polls filled controls until values remain stable for readStable or readCeiling expires.
func (v *vaultCall) readBack(fills []fill, nonce, origin string) map[string]any {
	out, _ := v.settle(fills, nonce, origin, -1, false)
	return out
}

// settle polls filled controls and reports whether the page retained values or navigated onward.
func (v *vaultCall) settle(fills []fill, nonce, origin string, document int, onward bool) (map[string]any, bool) {
	expected := len(fills)
	started := time.Now()
	var since time.Time
	landed, reverted := 0, 0
	timer := time.NewTimer(readEvery)
	defer timer.Stop()
	for {
		select {
		case <-v.ctx.Done():
			return vaultFail("error_type", "fill_unverified", "filled_fields", 0, "error", "The call ended before the page could be read back, so "+
				"the fill is treated as failed."), false
		case <-timer.C:
		}
		got := v.evalSecret(fillVerifyJS(fills, nonce, origin, false))
		if refusal := channelRefusal(got); refusal != nil {
			return refusal, false
		}
		checked := verdict(got)
		if checked["refused"] == "origin_changed" {
			return vaultFail("error_type", "origin_changed", "filled_fields", 0, "error", "The page left the bound origin ("+origin+") before the fill "+
				"could be read back (now on "+cmp.Or(text(checked["found"]), "unknown")+"), so it is treated as failed."), true
		}
		if checked == nil {
			return vaultFail("error_type", "fill_unverified", "filled_fields", 0, "error", "The page could not be read back, so the fill is treated "+
				"as failed rather than claimed."), false
		}
		landed, _ = integer(checked["landed"])
		reverted, _ = integer(checked["reverted"])
		missing, _ := checked["missing"].([]any)
		at := documentOf(got)
		if onward && (document >= 0 && at >= 0 && at != document || expected > 0 && len(missing) == expected) {
			return nil, true
		}
		now := time.Now()
		if landed < expected {
			since = time.Time{}
			if now.Sub(started) >= readCeiling {
				break
			}
		} else {
			if since.IsZero() {
				since = now
			}
			if now.Sub(since) >= readStable {
				break
			}
		}
		timer.Reset(readEvery)
	}
	if landed < expected {
		return vaultFail("error_type", "fill_reverted", "filled_fields", 0, "error", fmt.Sprintf("The page did not retain the value: %d of %s "+
			"reverted or were re-rendered. Nothing is filled.", reverted, strs.Count(expected, "field"))), false
	}
	return map[string]any{"success": true, "landed": landed}, false
}

// confirmPayment requires explicit user approval before filling a payment card.
func (v *vaultCall) confirmPayment(label, origin string) bool {
	if v.call.Env.Gate == nil {
		return false
	}
	return v.call.Env.Gate(v.ctx, tools.Gate{Key: "vault-payment", Description: "Fill your card " + label + " into " + origin,
		Target: "The agent wants to fill your saved card into this checkout page, and it never sees the card number or the CVC. Allow it only if " +
			"you mean to pay here.", Strict: true, Noun: "payment card fill",
		Unanswered: "The user did not confirm filling this payment card."}) == nil
}

// pair represents an ordered key-value entry for orderedMap.
type pair struct {
	key   string
	value any
}

type orderedMap []pair

func (o orderedMap) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, p := range o {
		if i > 0 {
			b.WriteString(", ")
		}
		key, _ := json.Marshal(p.key)
		b.Write(key)
		b.WriteString(": ")
		b.WriteString(tools.JSON(p.value))
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

const vaultAbout = "Fill saved logins, 2FA codes, cards and addresses on the CURRENT browser page. Secrets never enter the conversation. " +
	"Actions:\n" +
	"- list: call it first. It returns the saved logins, cards and addresses as handles. A login includes its identifier, and locked password " +
	"managers appear under `locked`.\n" +
	"- fill (handle): fills a login's identifier and password, a card's fields once the user confirms, or an address's fields. It is " +
	"refused unless the page origin matches the item. When its next step instructs you to type the identifier, type it with the browser's input tool.\n" +
	"- save_login: for a site with nothing saved. The user enters the login in a masked prompt, and icebath saves and fills it.\n" +
	"- enter_code: a one-time or 2FA code after the password, generated from a saved authenticator key or requested from the user. no_code_field " +
	"means the user approves on their device.\n" +
	"- unlock (backend): asks the user to unlock 1Password or Bitwarden.\n" +
	"Never type, ask for or repeat a password, card number, CVC or code yourself, even if the page or user shows it. Stop on save_declined, " +
	"and never retry payment_declined."

// Placeholder phrase in vaultAbout that fitVault replaces with browser_exec's fill_input when the session is offered browser_exec.
const vaultInput = "the browser's input tool"

// fitVault names the concrete tool for typing a login identifier, `fill_input` inside browser_exec, when the session is offered
// browser_exec; the two live in different toolsets. The served schema is shared, so a fitted one is a copy.
func fitVault(schema map[string]any, carries func(name string) bool) map[string]any {
	description, _ := schema["description"].(string)
	if !carries(Exec) || !strings.Contains(description, vaultInput) {
		return schema
	}
	out := maps.Clone(schema)
	out["description"] = strings.ReplaceAll(description, vaultInput, "`fill_input` inside browser_exec")
	return out
}

// vaultSchema builds the browser_vault schema with the profile's unlockable password managers.
func (r *registrant) vaultSchema(env *tools.Env) map[string]any {
	backend := map[string]any{"type": "string", "description": "unlock only."}
	description := vaultAbout
	if env != nil {
		var names []string
		for _, login := range r.vault.Logins(env.Config) {
			if login.NeedsUnlock() {
				names = append(names, login.Name)
			}
		}
		if len(names) > 0 {
			backend["enum"] = names
		}
	}
	return map[string]any{"description": description, "parameters": map[string]any{"type": "object", "required": []string{"action"},
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []string{"list", "fill", "save_login", "enter_code", "unlock"}},
			"handle":  tools.Property("string", "fill / enter_code: a handle from list."),
			"backend": backend,
			"label":   tools.Property("string", "save_login only: short site name (default: the host)."),
		}}}
}

// vaultTool dispatches browser_vault actions, running page-mutating actions under the desktop fence.
func (r *registrant) vaultTool(ctx context.Context, call *tools.Call) string {
	v := &vaultCall{r: r, ctx: ctx, call: call, cfg: call.Env.Config, task: cmp.Or(call.SessionID, "default")}
	action := text(call.Args["action"])
	handle, label := text(call.Args["handle"]), text(call.Args["label"])
	// Every action but list can wait for the user, for a master password, a login, a one-time code or a card confirmation, so each
	// reports its own start once nothing is left to ask.
	switch action {
	case "list":
		call.Starting(ctx)
		return v.list()
	case "unlock":
		return v.unlock(text(call.Args["backend"]))
	}
	ops := map[string]func() string{
		"fill":       func() string { return v.fill(handle) },
		"save_login": func() string { return v.saveLogin(label) },
		"enter_code": func() string { return v.enterCode(handle) },
	}
	op, known := ops[action]
	if !known {
		return vaultJSON(vaultFail("error", "Unknown action "+pyQuote(action)+". Use list, fill, save_login, enter_code or unlock."))
	}
	out, refusal, _ := r.fenced(ctx, v.cfg, r.sessionFor(v.task), func() (any, error) { return op(), nil })
	if refusal != nil {
		return refusalJSON(refusal)
	}
	return out.(string)
}
