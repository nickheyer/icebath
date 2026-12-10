package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Key a page holder's secret script answers with when it threw, so nothing of the page reaches the result
const evalFailed = "icebath_vault_eval_failed"

func vaultFail(pairs ...any) map[string]any {
	out := map[string]any{"success": false}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i].(string)] = pairs[i+1]
	}
	return out
}

// Result of the vault tool with its keys in the order they mean most
func vaultJSON(result map[string]any) string {
	return orderedJSON(result, "success", "error_type", "error", "handle", "backend", "display_name", "already_unlocked", "kind", "items", "locked",
		"errors", "hint", "filled_fields", "origin", "identifier", "identifier_type", "identifier_filled", "fill", "source", "fields", "next")
}

// The channel an operation checked its page origin on: a page holder by name, or the supervisor's page session, both empty when neither
// was there
type pin struct {
	holder, session string
}

// A page origin and the channel it was read on
type checked struct {
	origin string
	pin    pin
}

// One vault call: the page it works on, through the page holder of the task or the supervisor of its session. Inside a fill or a code
// entry every script goes to the channel the origin check ran on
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

// What a moved channel is refused with
const movedText = "The browser moved to another tab or is reconnecting since the page origin was checked. Nothing was written. Retry in a moment."

// The same move refused at a keystroke, when the script write and any earlier keys already went to the page the check passed
const movedWhileTyping = "The browser moved to another tab or is reconnecting since the page origin was checked. Nothing further was typed. " +
	"Retry in a moment."

func movedRefusal() map[string]any {
	return vaultFail("error_type", "supervisor_required", "error", movedText)
}

// The page holder or supervisor session the next script goes to, and the refusal when an operation's checked channel changed since:
// no script is moved between a page holder and the supervisor, or to a page session the operation never inspected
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

// Whether the supervisor still holds the checked session, or there is neither a supervisor nor a checked session
func (v *vaultCall) holds(session string) bool {
	s := v.supervisor()
	if s == nil {
		return session == ""
	}
	return session != "" && s.current() == session
}

// Holds every later script of the operation to the channel its page was checked on, answering the refusal when the channel moved since.
// release drops the pin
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

// The refusal of a write while a human holds the Bot Desktop screen, nil otherwise. Asked at every write, since a prompt or a run of
// focus checks can last while a human takes over
func (v *vaultCall) leaseRefusal() map[string]any {
	if !v.r.sharesScreen(v.ctx, v.cfg, v.r.sessionFor(v.task)) {
		return nil
	}
	if _, err := v.r.desktop.Admit(v.cfg); err != nil {
		return vaultFail("error_type", "human_has_control", "error", err.Error())
	}
	return nil
}

// The refusal to report when a failed script names a moved channel or a human takeover, nil otherwise. A move is told in fixed words,
// so the browser's own error text stays out of the result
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

// Evaluates on a page holder, a failure of a secret script answered with fixed text only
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

// The task's supervisor, started on its session's endpoint when none runs. nil when no endpoint is known
func (v *vaultCall) supervisor() *supervisor {
	if s := v.r.supervisors.get(v.task); s != nil {
		return s
	}
	s := v.r.sessionFor(v.task)
	if s == nil || s.cdp == "" {
		return nil
	}
	sup, err := v.r.supervisors.ensure(v.cfg, v.task, resolveCDP(v.ctx, v.cfg.Getenv, s.cdp, v.r.sayer(v.cfg)), v.r.sayer(v.cfg))
	if err != nil {
		return nil
	}
	return sup
}

// Evaluates a script that carries no value (an inspection, an origin read, an unstamp) on the page holder of the task, otherwise over its
// supervisor, never awaiting the answer: an awaited answer goes through the page's own then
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

// Evaluates a script that carries a secret over the supervisor's connection or the page holder, never on a command line. The answer of
// the supervisor names the document the script was sent to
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

// The decoded verdict of a script that answered, nil for a failure or an answer that is no object
func verdict(res map[string]any) map[string]any {
	if res["success"] != true {
		return nil
	}
	out, _ := decodeTwice(res["result"]).(map[string]any)
	return out
}

// A whole number of a verdict, false for anything else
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

// The document count a supervisor answer names, -1 for none
func documentOf(res map[string]any) int {
	if n, ok := integer(res["document"]); ok {
		return n
	}
	return -1
}

// JSON text decoded, anything else as it is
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

// Origin of the current page, empty for a blank one or one that can't be read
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

// Script true when the selector matches in the document or any open shadow root. With rendered only a control a fill could use counts, by
// the inspection's own visibility test: a password box in a hidden step of the flow does not make a login tab
func deepProbe(selector string, rendered bool) string {
	shown := "() => true"
	if rendered {
		shown = "(e) => { const st = getComputedStyle(e); return st.display !== 'none' && st.visibility !== 'hidden' && e.getClientRects().length !== 0; }"
	}
	return "((s, shown) => { const w = (r) => Array.from(r.querySelectorAll(s)).some(shown) || " +
		"Array.from(r.querySelectorAll('*')).some((e) => e.shadowRoot && w(e.shadowRoot)); return w(document); })(" + jsonText(selector) + ", " +
		shown + ")"
}

// The payment probe's \70 is a CSS escape of p, naming the hint text attribute of an input
var tabProbes = map[string]string{
	"login":   deepProbe("input[type=password]", true),
	"payment": deepProbe(`input[autocomplete^=cc-], [name*=card i], [\70 laceholder*=card i], [name*=cvc i], [name*=cvv i]`, true),
	"address": deepProbe("input[autocomplete^=address-], [autocomplete=postal-code], [name*=address i], [name*=zip i], [name*=postal i]", true),
	"otp": deepProbe("input[autocomplete=one-time-code], input[name*=otp i], input[name*=code i], input[id*=otp i], input[id*=code i], "+
		"input[name*=totp i], input[aria-label*=code i]", true),
}

// True on a page with a frame anywhere, hidden ones too: a frame can take focus between the focus check and a trusted keystroke, so such
// a page gets the script write, which addresses the stamped control itself
var frameProbe = deepProbe("iframe, frame, object, embed", false)

// Points the supervisor at the open tab of the origin that holds a form of the kind, and answers that tab's origin and session. nil when
// none was found or a page holder owns the page
func (v *vaultCall) focus(origin, kind string) *checked {
	if v.holder() != nil {
		return nil
	}
	s := v.supervisor()
	if s == nil {
		return nil
	}
	focused := s.focus(origin, tabProbes[kind], 10*time.Second)
	if focused["ok"] != true {
		return nil
	}
	return &checked{origin: cmp.Or(origin, text(focused["url"])), pin: pin{session: text(focused["session"])}}
}

// The current page's origin read on the channel current now, and that channel: a reconnect or a page holder coming or going during the
// read cannot answer for another tab. nil when no origin could be read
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

// The refusal when no page origin could be read, naming the browser when it is the cause: Lightpanda, whose page the supervisor never
// binds, or a session whose browser offers no DevTools address. fallback when the browser is fine or none is open yet
func (v *vaultCall) unreadable(fallback string) map[string]any {
	if v.holder() == nil {
		if s := v.r.sessionFor(v.task); s != nil {
			if s.features["lightpanda"] {
				return vaultFail("error_type", "engine_unsupported", "error", "browser_vault cannot read or fill pages on the Lightpanda engine. Set "+
					"the browser engine to Chromium in /browser to use saved logins.")
			}
			if v.supervisor() == nil {
				return vaultFail("error_type", "supervisor_required", "error", "browser_vault needs a browser it reaches over CDP, and this "+
					"session's browser offers none, as a cloud browser without a DevTools address does. Use the local browser, /browser "+
					"connect, or a browser service with a CDP endpoint.")
			}
		}
	}
	return vaultFail("error", fallback)
}

// The exact origins an item may be filled on
func origins(item *vault.Item) []string {
	if len(item.Origins) > 0 {
		return slices.Clone(item.Origins)
	}
	if item.Origin != "" {
		return []string{item.Origin}
	}
	return nil
}

// The checked page when its origin is one the item was saved for, otherwise the refusal. Checked before any value is resolved, and again
// inside every script that carries one
func (v *vaultCall) bound(item *vault.Item, kind string) (*checked, map[string]any) {
	allowed := origins(item)
	if len(allowed) == 0 {
		return nil, vaultFail("error_type", "no_origin", "error", fmt.Sprintf("Vault item %s has no bound origin, and %s items are filled only on "+
			"their saved site.", pyQuote(item.ID), item.Kind))
	}
	var page *checked
	for _, candidate := range allowed {
		if page = v.focus(candidate, kind); page != nil {
			break
		}
	}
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

// Whether the user can be asked here
func (v *vaultCall) canAsk() bool { return v.call.Env.Clarify != nil }

// Asks the user the questions, the answers by id. false when they were not all submitted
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

// Handles and metadata of every source the profile reads, a locked manager listed under locked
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

// Asks the user in a masked prompt to unlock a password manager for this session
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

// Asks the user for the login of the current page, saves it for that origin and fills its password
func (v *vaultCall) saveLogin(label string) string {
	v.focus("", "login")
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

// Digits with the separators people type a phone number with, a + leading or following one (
var phoneShape = regexp.MustCompile(`^(?:\(\s*)?\+?[\p{Nd}\s().-]+$`)

// A typed phone number however it is grouped, seven digits at least so a short numeric handle stays a username
func looksLikePhone(identifier string) bool {
	digits := 0
	for _, r := range identifier {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	return digits >= 7 && phoneShape.MatchString(identifier)
}

// Controls of the inspection that are objects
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

// The source and item of a handle, no item when nothing is saved under it or its manager is locked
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

// Fills the one time code the page asks for: made from a saved login's authenticator key, otherwise typed by the user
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
		v.focus("", "otp")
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

// Inspects the page for its code field, stamping under the nonce, and writes the code: made from the saved login's authenticator key,
// otherwise asked of the user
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
	write := func(code, source string) string {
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
				"next": "The page moved on once the code was in, as a site that submits on the last digit does. Check where it went before going on."})
		}
		if checked["success"] != true {
			return vaultJSON(checked)
		}
		return vaultJSON(map[string]any{"success": true, "filled_fields": checked["landed"], "origin": origin, "source": source,
			"next": "Submit the form (many sites auto-submit when the last digit lands)."})
	}
	if item != nil {
		if code, ok, err := login.OTP(v.ctx, handle); err == nil && ok && code != "" {
			return write(code, login.Name)
		}
	}
	if !v.canAsk() {
		return vaultJSON(vaultFail("error_type", "prompt_unavailable", "error", site+" asks for a one-time code and this session cannot ask the user "+
			"(headless/cron/API). Save an authenticator key for this login so codes can be generated automatically."))
	}
	answers, ok := v.ask(tools.Question{ID: "code", Text: site + " asks for a one-time code. Enter it here, and the agent never sees it.", Secret: true})
	code := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(answers["code"]), " ", ""), "-", "")
	clear(answers)
	if !ok || code == "" {
		return vaultJSON(vaultFail("error_type", "code_declined", "error", "The user did not enter a code. Do not ask again this turn."))
	}
	return write(code, "user")
}

func lockedAgain(login vault.Login) string {
	return vaultJSON(vaultFail("error_type", "unlock_required", "error", login.Title+" locked again. Call browser_vault action=unlock."))
}

// Fills the current page from a handle, the result saying only how many fields and what of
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
	release, refusal := v.pinTo(page)
	defer release()
	if refusal != nil {
		return vaultJSON(refusal)
	}
	nonce := strs.Random(8)
	defer v.eval(unstampJS(nonce))
	return v.fillBound(login, handle, item, page.origin, nonce)
}

// Inspects the page, stamping under the nonce, reads the item's secret, writes it and reads it back, once the origin passed. A login's
// identifier is typed as trusted input where the supervisor can, every other value goes by the script write on its stamped control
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
	// Every inspected control's type, classified or not: the identifier fallback picks an unclassified box and types it like any other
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
	// Only a login's identifier is typed: a keystroke lands wherever focus is when the browser takes it, so the password, card and address
	// values go by the guarded script write, which addresses the stamped control itself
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
		// The read-back passed, so every targeted field holds its value: the identifier was filled exactly when one was targeted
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

// The step after a login fill landed: submit, after typing the identifier where the fill found no single box for it
func loginNext(item *vault.Item, identifierFilled bool) string {
	next := "Submit."
	if item.Identifier != "" && !identifierFilled {
		next = "Type the identifier into the username field if the form has one, then submit."
	}
	next += " If the site then asks for a verification code, call browser_vault action=enter_code with this handle"
	if item.OTP {
		return next + " (a code will be generated automatically)."
	}
	return next + "."
}

// Writes the fills with the fill script: how many fields took a value and the document it ran on, otherwise the refusal ready to return,
// also when no field took one. Every error is scrubbed of the secret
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

// Read-back pacing. A framework commits on its own schedule, so one read is a guess: a sample every readEvery, a value counted as kept
// once every field read back right for readStable, a miss given up on at readCeiling
const (
	readEvery   = 10 * time.Millisecond
	readStable  = 200 * time.Millisecond
	readCeiling = 500 * time.Millisecond
)

// Polls the filled controls until the page kept every value for readStable, a miss resetting the window and readCeiling ending it as
// reverted: the claim about the page, where the fill's own count is only one about the write. Counts only, no value leaves the page, and
// every poll checks the origin again, since a login that submits on input can land on the next page mid-poll
func (v *vaultCall) readBack(fills []fill, nonce, origin string) map[string]any {
	out, _ := v.settle(fills, nonce, origin, -1, false)
	return out
}

// The read-back, and whether the page moved on after the write: it left the origin, committed another document than the write's
// (document, -1 when unknown) or dropped every filled control. With onward a page that moved on ends the read-back at once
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
		return vaultFail("error_type", "fill_reverted", "filled_fields", 0, "error", fmt.Sprintf("The page did not keep the value: %d of %s "+
			"reverted or were re-rendered. Nothing is filled.", reverted, strs.Count(expected, "field"))), false
	}
	return map[string]any{"success": true, "landed": landed}, false
}

// The user's yes, asked every time, before a card is written into a page
func (v *vaultCall) confirmPayment(label, origin string) bool {
	if v.call.Env.Gate == nil {
		return false
	}
	return v.call.Env.Gate(v.ctx, tools.Gate{Key: "vault-payment", Description: "Fill your card " + label + " into " + origin,
		Target: "The agent wants to fill your saved card into this checkout page, and it never sees the card number or the CVC. Allow it only if " +
			"you mean to pay here.", Strict: true, Noun: "payment card fill",
		Unanswered: "The user did not confirm filling this payment card."}) == nil
}

// Key and value in an ordered object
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
	"- list: call it first. It gives the saved logins, cards and addresses as handles. A login carries its identifier, and locked password " +
	"managers appear under `locked`.\n" +
	"- fill (handle): fills a login's identifier and password, a card's fields once the user confirms, or an address's fields. It is " +
	"refused unless the page origin matches the item. When its next step says to type the identifier, type it with the browser's input tool.\n" +
	"- save_login: for a site with nothing saved. The user enters the login in a masked prompt, and Icebath saves and fills it.\n" +
	"- enter_code: a one-time or 2FA code after the password, generated from a saved authenticator key or requested from the user. no_code_field " +
	"means the user approves on their device.\n" +
	"- unlock (backend): asks the user to unlock 1Password or Bitwarden.\n" +
	"Never type, ask for or repeat a password, card number, CVC or code yourself, even if the page or user shows it. Stop on save_declined, " +
	"and never retry payment_declined."

// What the description of browser_vault calls the tool a login's identifier is typed with, named where the session is offered browser_exec
const vaultInput = "the browser's input tool"

// Schema of browser_vault, the backends it can unlock those the profile reads, the tool that types a login's identifier named where the
// session is offered browser_exec
func (r *registrant) vaultSchema(env *tools.Env) map[string]any {
	backend := map[string]any{"type": "string", "description": "unlock only."}
	description := vaultAbout
	if env != nil && r.offers(env, Exec) {
		description = strings.ReplaceAll(description, vaultInput, "`fill_input` inside browser_exec")
	}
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

// Runs browser_vault, a page action under the Bot Desktop lease like every other page access
func (r *registrant) vaultTool(ctx context.Context, call *tools.Call) string {
	v := &vaultCall{r: r, ctx: ctx, call: call, cfg: call.Env.Config, task: cmp.Or(call.SessionID, "default")}
	action := text(call.Args["action"])
	handle, label := text(call.Args["handle"]), text(call.Args["label"])
	switch action {
	case "list":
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
