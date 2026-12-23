package server

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// keyNames maps each name a client may send for a key, lowercased with spaces, dashes and underscores taken out, to its name in the
// protocol vocabulary (protocolv1.Key.name): the vocabulary itself, common aliases, and the keypad names, of which those that type a
// character are named by that character.
var keyNames = sync.OnceValue(func() map[string]string {
	names := map[string]string{}
	for _, name := range []string{"esc", "enter", "tab", "backspace", "delete", "insert", "space", "up", "down", "left", "right", "home",
		"end", "pgup", "pgdn"} {
		names[name] = name
	}
	for n := 1; n <= 24; n++ {
		names["f"+strconv.Itoa(n)] = "f" + strconv.Itoa(n)
	}
	for alias, name := range map[string]string{
		"escape": "esc", "return": "enter", "ret": "enter", "bs": "backspace", "back": "backspace", "del": "delete", "ins": "insert",
		"spacebar": "space", "pagedown": "pgdn", "pgdown": "pgdn", "next": "pgdn", "pageup": "pgup", "prior": "pgup",
		"arrowup": "up", "arrowdown": "down", "arrowleft": "left", "arrowright": "right",
		"equal": "=", "plus": "+", "minus": "-", "mul": "*", "multiply": "*", "div": "/", "divide": "/", "comma": ",", "period": ".",
		"decimal": ".", "sep": ",", "separator": ",",
		"kpenter": "enter", "kpequal": "=", "kpplus": "+", "kpminus": "-", "kpmultiply": "*", "kpmul": "*", "kpdivide": "/",
		"kpdiv": "/", "kpcomma": ",", "kpdecimal": ".", "kpperiod": ".", "kpsep": ",", "kpseparator": ",", "kpup": "up", "kpdown": "down",
		"kpleft": "left", "kpright": "right", "kphome": "home", "kpend": "end", "kppgup": "pgup", "kppageup": "pgup", "kppgdn": "pgdn",
		"kppgdown": "pgdn", "kppagedown": "pgdn", "kpinsert": "insert", "kpdelete": "delete", "kptab": "tab", "kpspace": "space",
	} {
		names[alias] = name
	}
	for digit := '0'; digit <= '9'; digit++ {
		names["kp"+string(digit)] = string(digit)
	}
	return names
})

// modifiers are the prefixes a client may put before a key name, each with the flag it stands for.
var modifiers = []struct {
	prefix string
	flag   func(*protocolv1.Key)
}{
	{"ctrl+", func(k *protocolv1.Key) { k.Ctrl = true }},
	{"control+", func(k *protocolv1.Key) { k.Ctrl = true }},
	{"alt+", func(k *protocolv1.Key) { k.Alt = true }},
	{"option+", func(k *protocolv1.Key) { k.Alt = true }},
	{"shift+", func(k *protocolv1.Key) { k.Shift = true }},
}

// canonicalKey returns key named in the protocol vocabulary, the one a widget is given: a modifier prefix of the name becomes its
// flag, an alias or keypad name becomes the name it stands for, a control character becomes the key that types it, and an uppercase
// single character becomes the lowercase one with shift set. A printable key with no text gets the text it types. A paste keeps its
// text whole, with no name and no modifier. A name outside the vocabulary is refused.
func canonicalKey(key *protocolv1.Key) (*protocolv1.Key, error) {
	if key == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the key a person pressed, or give the text they pasted.")
	}
	out := &protocolv1.Key{Text: key.GetText(), Ctrl: key.GetCtrl(), Alt: key.GetAlt(), Shift: key.GetShift()}
	if key.GetPaste() {
		if out.Text == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "A paste carries the text that was pasted.")
		}
		return &protocolv1.Key{Text: out.Text, Paste: true}, nil
	}
	name := key.GetName()
	for {
		at := -1
		for i, modifier := range modifiers {
			if len(name) > len(modifier.prefix) && strings.EqualFold(name[:len(modifier.prefix)], modifier.prefix) {
				at = i
				break
			}
		}
		if at < 0 {
			break
		}
		modifiers[at].flag(out)
		name = name[len(modifiers[at].prefix):]
	}
	if name == "" {
		if utf8.RuneCountInString(out.Text) != 1 {
			return nil, connect.NewError(connect.CodeInvalidArgument, "Name the key a person pressed: a key with no name needs the one "+
				"character it types.")
		}
		name = out.Text
	}
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		switch {
		case r == ' ':
			name = "space"
		case unicode.IsControl(r):
			named, ok := controlKey(r, out)
			if !ok {
				return nil, refusedKey(name)
			}
			if out.Text == name {
				out.Text = ""
			}
			if out.Ctrl && utf8.RuneCountInString(named) == 1 {
				out.Name = named
				return out, nil
			}
			name = named
		default:
			lower := unicode.ToLower(r)
			if lower != r {
				out.Shift = true
			}
			out.Name = string(lower)
			if out.Text == "" && !out.Ctrl && !out.Alt {
				out.Text = string(r)
				if out.Shift {
					out.Text = string(unicode.ToUpper(lower))
				}
			}
			return out, nil
		}
	}
	canonical, ok := keyNames()[strings.NewReplacer(" ", "", "-", "", "_", "").Replace(strings.ToLower(name))]
	if !ok {
		return nil, refusedKey(name)
	}
	out.Name = canonical
	if out.Text == "" && !out.Ctrl && !out.Alt {
		switch {
		case canonical == "space":
			out.Text = " "
		case utf8.RuneCountInString(canonical) == 1:
			out.Text = canonical
		}
	}
	return out, nil
}

// controlKey returns the name of the key that types the control character r, setting ctrl on key for a character typed with it.
func controlKey(r rune, key *protocolv1.Key) (string, bool) {
	switch {
	case r == '\t':
		return "tab", true
	case r == '\r' || r == '\n':
		return "enter", true
	case r == 0x1b:
		return "esc", true
	case r == '\b' || r == 0x7f:
		return "backspace", true
	case r == 0:
		key.Ctrl = true
		return "space", true
	case r >= 1 && r <= 26:
		key.Ctrl = true
		return string('a' + r - 1), true
	}
	return "", false
}

// refusedKey is the error for a key name outside the protocol vocabulary.
func refusedKey(name string) error {
	return connect.NewError(connect.CodeInvalidArgument, "Key "+strconv.Quote(name)+" is not one a widget understands. Name it esc, "+
		"enter, tab, backspace, delete, insert, space, an arrow (up, down, left, right), home, end, pgup, pgdn, f1 to f24, or one "+
		"character, with ctrl+, alt+ or shift+ before it.")
}
