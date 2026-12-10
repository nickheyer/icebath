package tools

import (
	"cmp"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/vault"
)

// Pause between the keys of a retype, about a fast person's pace: a mask processes keystrokes as they arrive, so a value typed one
// character at a time keeps what a bulk insert loses
const typePerKey = 60 * time.Millisecond

// The refusals of insertText that name a page move, by their code, as the error type and the words a fill reports
var insertRefusals = map[string][2]string{
	"session_changed": {"supervisor_required", movedWhileTyping},
	"document_changed": {"page_navigated", "The page navigated after the focus check, before the value could be typed. Nothing further was " +
		"typed. Retry once the page settles."},
}

// Whether two controls sit in the same form, formless ones together
func sameForm(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// The username, email or phone control of a login's identifier, none without an identifier. With a password field only a control of the
// password's form is a candidate, a formless password taking only formless ones, so a newsletter or search box elsewhere is never the
// identifier. The best classified candidate wins, and without one the single other text box of that form the classifier does not
// exclude, since a framework's phone box often says nothing to score. On a step with no password field yet the best classified control
// of the page takes it, formless first. A saved phone number reads back as tel, the one token that lets a mask regroup its digits
func identifierFill(all []classified, raw []any, password []fill, identifier, kind string) []fill {
	if identifier == "" {
		return nil
	}
	token := func(guess string) string {
		if kind == "phone" {
			return "tel"
		}
		return guess
	}
	anchored := len(password) > 0
	var form *int
	if anchored {
		for _, c := range all {
			if c.control.Index == password[0].Index {
				form = c.control.Form
				break
			}
		}
	}
	// A box enter_code would write a code into is not the identifier unless the page declares a login token on it: a code box of type
	// tel would otherwise outscore a labelled username box
	var fields []classified
	for _, c := range all {
		if c.token != "username" && c.token != "email" && c.token != "tel" {
			continue
		}
		if anchored && !sameForm(c.control.Form, form) || c.score != 100 && len(classifyCodes([]control{c.control})) > 0 {
			continue
		}
		fields = append(fields, c)
	}
	if len(fields) > 0 {
		apart := func(c classified) int {
			if sameForm(c.control.Form, form) {
				return 0
			}
			return 1
		}
		best := slices.MinFunc(fields, func(a, b classified) int {
			return cmp.Or(cmp.Compare(apart(a), apart(b)), cmp.Compare(b.score, a.score), cmp.Compare(a.control.Index, b.control.Index))
		})
		return []fill{{best.control.Index, token(best.token), identifier}}
	}
	if !anchored {
		return nil
	}
	taken := map[int]bool{}
	for _, f := range password {
		taken[f.Index] = true
	}
	box, ok := singleBox(raw, form, taken)
	if !ok {
		return nil
	}
	return []fill{{box, token("username"), identifier}}
}

// The only text box of the form outside taken that is neither excluded from logins nor a code box, false when there is none or more than
// one: ambiguous, so nothing is filled rather than guessed
func singleBox(raw []any, form *int, taken map[int]bool) (int, bool) {
	var candidates []int
	for _, entry := range raw {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		c, err := controlOf(obj)
		if err != nil || taken[c.Index] || c.Type != "text" && c.Type != "tel" && c.Type != "email" {
			continue
		}
		if !sameForm(c.Form, form) || isExcludedLogin(c) || len(classifyCodes([]control{c})) > 0 {
			continue
		}
		candidates = append(candidates, c.Index)
	}
	if len(candidates) != 1 {
		return 0, false
	}
	return candidates[0], true
}

// The supervisor that types a login's identifier as trusted input, nil to write every value by script: a page holder owns its page and
// has no DevTools channel, an operation whose channel moved is refused by its first script, and a frame anywhere on the page can take
// focus between the check and the keystroke
func (v *vaultCall) typist() *supervisor {
	p, _, refusal := v.channel()
	if refusal != nil || p != nil {
		return nil
	}
	s := v.supervisor()
	if s == nil {
		return nil
	}
	if probe := v.eval(frameProbe); probe["result"] == true {
		return nil
	}
	return s
}

// Fills a login's identifier with trusted typing, which a framework-controlled input accepts where it reverts a script write. Input goes
// to whatever holds focus, so focus is asserted before every insert, once per field and before every key of a retype, every insert goes
// to the page session the operation checked and the document the focus check ran on, and each field is read back after it. A focus that
// drifted or a value the page reverted ends the whole fill, nothing further typed. The scripted fills (the password, select controls) go
// by the guarded script write on their stamped controls, never by keystroke. Answers ok with the count, or ok false with the refusal
func (v *vaultCall) trustedTyping(s *supervisor, typed, scripted []fill, origin, nonce string, secret map[string]string) map[string]any {
	// The latest script's failure, and the document it ran on
	var failure map[string]any
	document := -1
	abort := func(kind, message string) map[string]any {
		if left := channelRefusal(failure); left != nil {
			left["ok"] = false
			return left
		}
		return map[string]any{"ok": false, "success": false, "error_type": kind, "filled_fields": 0, "error": vault.Scrub(message, secret)}
	}
	run := func(expression string) map[string]any {
		res := v.evalSecret(expression)
		failure = nil
		if res["success"] != true {
			failure = res
		}
		document = documentOf(res)
		return verdict(res)
	}
	if v.pin == nil || v.pin.session == "" {
		return abort("fill_unverified", "The browser has no attached page to type into, so nothing was written.")
	}
	session := v.pin.session
	// Types into the document the focus check ran on (at): one that committed since is refused by the supervisor
	insert := func(value string, at int) map[string]any {
		// The admissions every secret script gets at its write: the channel the origin check ran on, and the screen a human can have
		// taken since
		if _, _, refusal := v.channel(); refusal != nil {
			return abort("supervisor_required", movedWhileTyping)
		}
		if taken := v.leaseRefusal(); taken != nil {
			return abort("human_has_control", text(taken["error"]))
		}
		got := s.insertText(value, session, at, 5*time.Second)
		if got["ok"] == true {
			return nil
		}
		if r, known := insertRefusals[text(got["code"])]; known {
			return abort(r[0], r[1])
		}
		return abort("fill_unverified", "The browser refused the trusted input for one field: "+cmp.Or(text(got["error"]), "input failed"))
	}
	// The page holding the stamps must still be on the bound origin: the tab can have navigated between the inspection and the first key
	if checked := run(originCheckJS(origin)); checked["ok"] != true {
		return abort("origin_changed", "Refused: the page navigated away from the bound origin ("+origin+") before the value could be typed (now "+
			"on "+cmp.Or(text(checked["found"]), "unknown")+"). Nothing was written.")
	}
	filled := 0
	if len(scripted) > 0 {
		wrote := run(fillJS(scripted, origin, nonce))
		if wrote == nil {
			return abort("fill_unverified", "The page could not be written to, so nothing was filled.")
		}
		if wrote["refused"] == "origin_changed" {
			return abort("origin_changed", "Refused: the page navigated away from the bound origin ("+origin+") before the fill could run (now on "+
				cmp.Or(text(wrote["found"]), "unknown")+"). Nothing was written.")
		}
		n, _ := integer(wrote["filled"])
		filled += n
	}
	// Types one field, reads it back, and retypes it key by key when a mask mangled it. nil when the field holds the value
	field := func(f fill) map[string]any {
		one := []fill{f}
		holds := func(checked map[string]any) bool {
			landed, _ := integer(checked["landed"])
			reverted, _ := integer(checked["reverted"])
			return landed == 1 && reverted == 0
		}
		focused := func(refocus bool) map[string]any {
			focus := run(focusJS(one, nonce, origin, refocus))
			if index, ok := integer(focus["focused"]); ok && index == f.Index {
				return nil
			}
			switch focus["refused"] {
			case "frame_on_page":
				return abort("frame_on_page", "Refused: a frame appeared on the page before the value could be typed, and a frame can take the "+
					"focus. Nothing further was typed.")
			case "origin_changed":
				return abort("origin_changed", "Refused: the page navigated away from the bound origin ("+origin+") while the value was being typed "+
					"(now on "+cmp.Or(text(focus["found"]), "unknown")+"). Nothing further was typed.")
			}
			return abort("focus_lost", "Refused: focus moved off the target field (tag "+cmp.Or(text(focus["tag"]), "unknown")+", focus now on "+
				cmp.Or(text(focus["found"]), "nothing")+") before the value could be typed. Nothing further was typed.")
		}
		key := func(value string, refocus bool) map[string]any {
			if aborted := focused(refocus); aborted != nil {
				return aborted
			}
			return insert(value, document)
		}
		if aborted := key(f.Value, true); aborted != nil {
			return aborted
		}
		verified := run(fillVerifyJS(one, nonce, origin, false))
		if verified == nil {
			return abort("fill_unverified", "The page could not be read back after the value was typed, so the fill is treated as failed.")
		}
		if holds(verified) {
			return nil
		}
		// A bulk insert lands wrong in a masked field: clear it and type one key at a time, focus asserted before every key, since a page
		// can move it after the first and the rest would land wherever it went. Only the first key may focus the field again
		run(clearJS(one, nonce, origin))
		for i, r := range []rune(f.Value) {
			if aborted := key(string(r), i == 0); aborted != nil {
				return aborted
			}
			timer := time.NewTimer(typePerKey)
			select {
			case <-timer.C:
			case <-v.ctx.Done():
				timer.Stop()
				return abort("fill_unverified", "The call ended while the value was being typed. Nothing further was typed.")
			}
		}
		if holds(run(fillVerifyJS(one, nonce, origin, false))) {
			return nil
		}
		return abort("fill_reverted", "The page rejected the value: the field did not hold it after it was typed key by key. Nothing is filled.")
	}
	for _, f := range typed {
		if aborted := field(f); aborted != nil {
			return aborted
		}
	}
	return map[string]any{"ok": true, "filled": filled + len(typed)}
}
