package tools

import (
	"cmp"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/vault"
)

// typePerKey is the delay between keystrokes during key-by-key retyping so input masks can process each key.
const typePerKey = 60 * time.Millisecond

// insertRefusal returns the tool error type and message for a supervisor insertText movement error code, and true when it knows the
// code.
func insertRefusal(code string) (kind, message string, known bool) {
	switch code {
	case "session_changed":
		return "supervisor_required", movedWhileTyping, true
	case "document_changed":
		return "page_navigated", "The page navigated after the focus check, before the value could be typed. Nothing further was typed. " +
			"Retry once the page settles.", true
	}
	return "", "", false
}

// sameForm reports whether two controls belong to the same form, or are both formless.
func sameForm(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// identifierFill selects the username, email, or phone control for a login identifier.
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
	// Exclude code fields unless explicitly annotated as a login token so type=tel code boxes do not outscore username fields.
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

// singleBox returns the sole non-excluded text/tel/email input index on form not in taken, or false if zero or multiple match.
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

// typist returns the supervisor for trusted keystroke typing, or nil when a page holder or frame requires script writes.
func (v *vaultCall) typist() *supervisor {
	p, _, refusal := v.channel()
	if refusal != nil || p != nil {
		return nil
	}
	s := v.supervisor()
	if s == nil {
		return nil
	}
	if probe := v.eval(frameProbe()); probe["result"] == true {
		return nil
	}
	return s
}

// trustedTyping types login identifiers via CDP Input.insertText with focus and document checks, writing scripted fields via fillJS.
func (v *vaultCall) trustedTyping(s *supervisor, typed, scripted []fill, origin, nonce string, secret map[string]string) map[string]any {
	// Track the latest script error and document counter.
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
	// Insert text into the document verified by the focus check.
	insert := func(value string, at int) map[string]any {
		// Re-verify the pinned channel and desktop lease before every write.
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
		if kind, message, known := insertRefusal(text(got["code"])); known {
			return abort(kind, message)
		}
		return abort("fill_unverified", "The browser rejected trusted input for a field: "+cmp.Or(text(got["error"]), "input failed"))
	}
	// Verify the tab is still on the bound origin before writing.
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
	// field types a single field, verifies the value, and falls back to key-by-key typing if an input mask altered it.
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
		// Retype character-by-character if bulk insert failed, re-verifying focus before each keystroke without refocusing after the first.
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
		return abort("fill_reverted", "The page rejected the value: the field did not retain it after key-by-key typing. Nothing is filled.")
	}
	for _, f := range typed {
		if aborted := field(f); aborted != nil {
			return aborted
		}
	}
	return map[string]any{"ok": true, "filled": filled + len(typed)}
}
