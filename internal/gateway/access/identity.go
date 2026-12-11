package access

import (
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
)

// schemes lists ID prefixes that indicate the ID type and are stripped when normalizing.
var schemes = []string{"tel:", "mailto:", "sip:", "user:", "uuid:", "id:"}

// forms returns all normalized lowercase forms of an ID or address: the raw text, bracketed or mention addresses,
// scheme-stripped forms, @-stripped handles, phone digit forms, WhatsApp bare numbers, and hex Nostr public keys.
// Two identifiers match when they share any normalized form.
func forms(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	add := func(form string) {
		if form = strings.ToLower(strings.TrimSpace(form)); form != "" && !slices.Contains(out, form) {
			out = append(out, form)
		}
	}
	add(text)
	// Extract email display-name address or Discord/Slack mention token.
	if open := strings.LastIndex(text, "<"); open >= 0 && strings.HasSuffix(text, ">") {
		inner, _, _ := strings.Cut(text[open+1:len(text)-1], "|")
		text = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(inner), "@!&#"))
		add(text)
	}
	for _, scheme := range schemes {
		if len(text) > len(scheme) && strings.EqualFold(text[:len(scheme)], scheme) {
			text = strings.TrimSpace(text[len(scheme):])
			add(text)
			break
		}
	}
	if handle, ok := strings.CutPrefix(text, "@"); ok {
		text = handle
		add(text)
	}
	if digits, ok := phone(text); ok {
		add(digits)
		// Also record the number without its leading "00" international dialing prefix.
		if abroad, ok := strings.CutPrefix(digits, "00"); ok && len(abroad) >= 7 {
			add(abroad)
		}
	}
	// Strip optional WhatsApp device suffix after ":" when the local part is digits.
	if name, server, ok := strings.Cut(text, "@"); ok && server != "" {
		number, _, device := strings.Cut(name, ":")
		if digits(number) {
			add(number)
			if device {
				add(number + "@" + server)
			}
		}
	}
	if key := npub(text); key != "" {
		add(key)
	}
	return out
}

// digits reports whether text contains only one or more ASCII digits.
func digits(text string) bool {
	if text == "" {
		return false
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// phone extracts digits from a phone number written with "+", spaces, parentheses, dots, or hyphens.
// Rejects strings that do not begin with "+", a digit, or "(" (such as negative group IDs) or contain fewer than 5 digits.
func phone(text string) (string, bool) {
	text = strings.TrimPrefix(strings.TrimSpace(text), "+")
	if text == "" || text[0] != '(' && (text[0] < '0' || text[0] > '9') {
		return "", false
	}
	var b strings.Builder
	for _, r := range text {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case unicode.IsSpace(r), strings.ContainsRune("().-", r):
		default:
			return "", false
		}
	}
	if b.Len() < 5 {
		return "", false
	}
	return b.String(), true
}

// bech32 defines the Bech32 character set used for Nostr public keys.
const bech32 = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// npub decodes a Bech32 Nostr public key ("npub1...") into lowercase hex, or returns empty if invalid or checksum fails.
func npub(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	data, ok := strings.CutPrefix(text, "npub1")
	if !ok || len(data) < 7 {
		return ""
	}
	values := make([]byte, 0, len(data))
	for _, r := range data {
		at := strings.IndexRune(bech32, r)
		if at < 0 {
			return ""
		}
		values = append(values, byte(at))
	}
	// Verify Bech32 checksum with expanded "npub" HRP: [3,3,3,3, 0, 14,16,21,2].
	check := []byte{3, 3, 3, 3, 0, 14, 16, 21, 2}
	if polymod(append(check, values...)) != 1 {
		return ""
	}
	var key []byte
	held, bits := 0, 0
	for _, value := range values[:len(values)-6] {
		held = held<<5 | int(value)
		if bits += 5; bits >= 8 {
			bits -= 8
			key = append(key, byte(held>>bits))
			held &= 1<<bits - 1
		}
	}
	if len(key) != 32 || bits >= 5 || held != 0 {
		return ""
	}
	return hex.EncodeToString(key)
}

// polymod computes the Bech32 checksum remainder.
func polymod(values []byte) uint32 {
	generators := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	check := uint32(1)
	for _, value := range values {
		top := check >> 25
		check = (check&0x1ffffff)<<5 ^ uint32(value)
		for i, generator := range generators {
			if top>>uint(i)&1 == 1 {
				check ^= generator
			}
		}
	}
	return check
}

// names holds all normalized forms for a user or chat.
type names map[string]bool

// known builds a names set from all normalized forms of the given strings.
func known(given ...string) names {
	out := names{}
	for _, name := range given {
		for _, form := range forms(name) {
			out[form] = true
		}
	}
	return out
}

// listed reports whether entries contains "*" or any ID sharing a normalized form with n.
func (n names) listed(entries []string) bool {
	for _, entry := range entries {
		if entry == "*" || n.is(entry) {
			return true
		}
	}
	return false
}

// is reports whether name shares any normalized form with n.
func (n names) is(name string) bool {
	return slices.ContainsFunc(forms(name), func(form string) bool { return n[form] })
}

// Names reports whether entry names the account known by any of given: they share a normalized form, so a phone number matches its
// chat app address, a WhatsApp number matches its device-suffixed address, a handle matches with or without its at sign, and a Nostr
// key matches in either encoding.
func Names(entry string, given ...string) bool {
	return known(given...).is(entry)
}

// sorted returns all normalized forms in lexicographical order.
func (n names) sorted() []string {
	out := make([]string, 0, len(n))
	for form := range n {
		out = append(out, form)
	}
	slices.Sort(out)
	return out
}

// among returns the non-wildcard elements in entries that match n, for removal operations.
func (n names) among(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if entry != "*" && n.is(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// topical reports whether entries matches the thread topic ("*", bare topic ID, or "<chat>:<topic>").
func topical(entries []string, chat names, thread string) bool {
	thread = strings.ToLower(strings.TrimSpace(thread))
	if thread == "" {
		return false
	}
	for _, entry := range entries {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "*" || entry == thread {
			return true
		}
		if at := strings.LastIndex(entry, ":"); at > 0 && entry[at+1:] == thread && chat.is(entry[:at]) {
			return true
		}
	}
	return false
}
