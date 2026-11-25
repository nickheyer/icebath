package access

import (
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
)

// Starts of an id that say what kind of thing it is and are no part of it, such as tel: before a phone number
var schemes = []string{"tel:", "mailto:", "sip:", "user:", "uuid:", "id:"}

// Everything one way of naming a person or a chat answers to, in lower case: the text as written, the address inside a name with angle
// brackets or a mention, the text without the kind it starts with, a handle without its @, a phone number as its digits alone, the
// number a WhatsApp address starts with, and the hex form of a Nostr public key. Two names are the same when they share one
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
	// A name with its address, as mail writes one, or a mention as Discord and Slack write one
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
		// The same number dialed from abroad
		if abroad, ok := strings.CutPrefix(digits, "00"); ok && len(abroad) >= 7 {
			add(abroad)
		}
	}
	// An address whose name is a number, as WhatsApp writes its people, with the device after a colon left out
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

// Whether the text is one or more digits and nothing else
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

// Digits of a phone number written with a plus, spaces, brackets, dots or dashes, false for text that is no phone number: one that starts
// with anything but a plus, a digit or a bracket, such as the id of a group that starts with a dash, or holds fewer than five digits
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

// Letters a Nostr public key is written in
const bech32 = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// Hex form of a Nostr public key written as npub1 and the letters after it, empty for text that is none or whose check letters are wrong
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
	// The check is over the kind spread out, a zero between, then the letters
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

// Remainder the check letters of bech32 text bring to one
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

// Everything a sender or a chat is known by, as the set of forms its names answer to
type names map[string]bool

// The forms of every name given
func known(given ...string) names {
	out := names{}
	for _, name := range given {
		for _, form := range forms(name) {
			out[form] = true
		}
	}
	return out
}

// Whether a list names it: a star names everything, any other entry what shares a form with it
func (n names) listed(entries []string) bool {
	for _, entry := range entries {
		if entry == "*" || n.is(entry) {
			return true
		}
	}
	return false
}

// Whether the name is one of those it is known by
func (n names) is(name string) bool {
	return slices.ContainsFunc(forms(name), func(form string) bool { return n[form] })
}

// The forms in order, for what is kept by them
func (n names) sorted() []string {
	out := make([]string, 0, len(n))
	for form := range n {
		out = append(out, form)
	}
	slices.Sort(out)
	return out
}

// The entries of a list a person wrote that name it, for taking them out again
func (n names) among(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if entry != "*" && n.is(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// Whether a list of topics names the topic of the chat: an entry is a topic of any chat, or a chat and a topic with a colon between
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
