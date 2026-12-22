package lang

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"golang.org/x/text/feature/plural"
)

// Text represents a localizable message or plain string with formatting arguments, rendered in the target language on output.
type Text struct {
	// Source format string (also used as the "other" plural form).
	english string
	// Singular form and selector value for plural messages.
	one    string
	count  any
	plural bool
	// Optional disambiguation context for identical English strings.
	context string
	// True for unformatted literal strings passed through without translation.
	plain bool
	args  []any
}

// T creates a localizable message from an English fmt format string and arguments. Text, Arg, and error arguments are localized recursively.
func T(english string, args ...any) Text {
	return Text{english: english, args: args}
}

// N creates a pluralized message whose form is selected by count. Include count in args as well if it should appear in the output.
func N(count any, one, other string, args ...any) Text {
	return Text{english: other, one: one, count: count, plural: true, args: args}
}

// As creates a message disambiguated by context when the same English string needs distinct translations.
func As(context, english string, args ...any) Text {
	return Text{english: english, context: context, args: args}
}

// Plain wraps an untranslatable literal string (such as a file path or user-entered name) as a Text.
func Plain(text string) Text {
	return Text{english: text, plain: true}
}

// Delimiters used to encode plural and context metadata into catalog keys.
const (
	ContextOpen  = " ⟨"
	ContextClose = "⟩"
	PluralMark   = " ⟨plural⟩ "
)

// Marked reports whether text contains delimiter characters reserved for catalog keys.
func Marked(text string) bool { return strings.ContainsAny(text, "⟨⟩") }

// Key returns the catalog lookup key for t, or "" for plain text.
func (t Text) Key() string {
	return Key(t.english, t.one, t.context, t.plural, t.plain)
}

// Key constructs a catalog lookup key from message components, returning "" when plain is true.
func Key(english, one, context string, plural, plain bool) string {
	switch {
	case plain:
		return ""
	case plural:
		return one + PluralMark + english
	case context != "":
		return english + ContextOpen + context + ContextClose
	}
	return english
}

// Parts decodes a catalog key produced by Key back into its English text, singular form, context, and plural flag.
func Parts(key string) (english, one, context string, plural bool) {
	if one, other, ok := strings.Cut(key, PluralMark); ok {
		return other, one, "", true
	}
	if at := strings.LastIndex(key, ContextOpen); at >= 0 && strings.HasSuffix(key, ContextClose) {
		return key[:at], "", key[at+len(ContextOpen) : len(key)-len(ContextClose)], false
	}
	return key, "", "", false
}

// Empty reports whether t has no source text.
func (t Text) Empty() bool { return t.english == "" && t.one == "" }

// String renders t in English.
func (t Text) String() string { return English().Say(t) }

// in renders t in l, falling back to English if no catalog entry exists.
func (t Text) in(l *Language) string {
	if t.plain {
		return t.english
	}
	format, found := "", false
	if entry, ok := l.entry(t.Key()); ok {
		format, found = entry.Form(l.form(t.count, t.plural)), true
	}
	if !found {
		format = t.english
		if t.plural && English().form(t.count, true) == plural.One {
			format = t.one
		}
	}
	return formatted(format, said(l, t.args))
}

// Resolve localizable arguments (Text, Arg, error) in l.
func said(l *Language, args []any) []any {
	if len(args) == 0 {
		return nil
	}
	out := make([]any, len(args))
	for i, arg := range args {
		switch a := arg.(type) {
		case Text:
			out[i] = a.in(l)
		case Arg:
			out[i] = a.in(l)
		case error:
			out[i] = l.Error(a)
		default:
			out[i] = arg
		}
	}
	return out
}

// formatted renders format with args using fmt.Sprintf, converting %w to %v, escaping literal '%' signs, and trimming trailing unused args (for plural forms that omit the count).
func formatted(format string, args []any) string {
	most := 0
	format = rewritten(format, func(found percent) string {
		if !found.placeholder {
			return "%%"
		}
		most = max(most, found.arg)
		for _, star := range found.stars {
			most = max(most, star)
		}
		if found.verb == 'w' {
			return format[found.start:found.end-1] + "v"
		}
		return format[found.start:found.end]
	})
	if most < len(args) {
		args = args[:most]
	}
	return fmt.Sprintf(format, args...)
}

// Error is a localizable error backed by a Text message and optional wrapped errors.
type Error struct {
	text    Text
	wrapped []error
}

// Errorf constructs a localizable Error from a format string and arguments, wrapping any %w error arguments for errors.Is and errors.As.
func Errorf(english string, args ...any) error {
	e := &Error{text: T(english, args...)}
	for _, verb := range Verbs(english) {
		if !strings.HasSuffix(verb.Verb, "w") || verb.Arg < 1 || verb.Arg > len(args) {
			continue
		}
		if wrapped, ok := args[verb.Arg-1].(error); ok && wrapped != nil {
			e.wrapped = append(e.wrapped, wrapped)
		}
	}
	return e
}

// Error returns the English error string.
func (e *Error) Error() string { return e.text.String() }

// Unwrap returns the wrapped errors.
func (e *Error) Unwrap() []error { return e.wrapped }

// Text returns the underlying localizable message.
func (e *Error) Text() Text { return e.text }

// chain walks err and its unwrapped errors in pre-order.
func chain(err error, each func(error)) {
	if err == nil {
		return
	}
	each(err)
	switch unwrapping := err.(type) {
	case interface{ Unwrap() error }:
		chain(unwrapping.Unwrap(), each)
	case interface{ Unwrap() []error }:
		for _, inner := range unwrapping.Unwrap() {
			chain(inner, each)
		}
	}
}

// textJSON is the JSON wire representation of Text.
type textJSON struct {
	English string    `json:"english,omitempty"`
	One     string    `json:"one,omitempty"`
	Count   *argJSON  `json:"count,omitempty"`
	Plural  bool      `json:"plural,omitempty"`
	Context string    `json:"context,omitempty"`
	Plain   bool      `json:"plain,omitempty"`
	Args    []argJSON `json:"args,omitempty"`
}

// argJSON encodes a single typed argument in textJSON.
type argJSON struct {
	S *string  `json:"s,omitempty"`
	I *int64   `json:"i,omitempty"`
	U *uint64  `json:"u,omitempty"`
	F *float64 `json:"f,omitempty"`
	B *bool    `json:"b,omitempty"`
	T *Text    `json:"t,omitempty"`
	A *Arg     `json:"a,omitempty"`
}

// Convert an argument into its JSON-serializable representation.
func kept(arg any) argJSON {
	switch a := arg.(type) {
	case nil:
		return argJSON{}
	case Text:
		return argJSON{T: &a}
	case Arg:
		return argJSON{A: &a}
	case string:
		return argJSON{S: &a}
	case bool:
		return argJSON{B: &a}
	case *Error:
		text := a.text
		return argJSON{T: &text}
	case error:
		text := a.Error()
		return argJSON{S: &text}
	}
	value := reflect.ValueOf(arg)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := value.Int()
		return argJSON{I: &n}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		n := value.Uint()
		return argJSON{U: &n}
	case reflect.Float32, reflect.Float64:
		if f := value.Float(); !math.IsNaN(f) && !math.IsInf(f, 0) {
			return argJSON{F: &f}
		}
	}
	text := fmt.Sprint(arg)
	return argJSON{S: &text}
}

// value restores the decoded argument value.
func (a argJSON) value() any {
	switch {
	case a.S != nil:
		return *a.S
	case a.I != nil:
		return *a.I
	case a.U != nil:
		return *a.U
	case a.F != nil:
		return *a.F
	case a.B != nil:
		return *a.B
	case a.T != nil:
		return *a.T
	case a.A != nil:
		return *a.A
	}
	return nil
}

// MarshalJSON writes the message with its plural, context and typed arguments, so it can be kept and said later in any language.
func (t Text) MarshalJSON() ([]byte, error) {
	out := textJSON{English: t.english, One: t.one, Plural: t.plural, Context: t.context, Plain: t.plain}
	if t.plural {
		count := kept(t.count)
		out.Count = &count
	}
	for _, arg := range t.args {
		out.Args = append(out.Args, kept(arg))
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads a message MarshalJSON wrote, or a plain JSON string as text that is never translated.
func (t *Text) UnmarshalJSON(data []byte) error {
	// Plain JSON strings decode as untranslatable literal text.
	var plain string
	if err := json.Unmarshal(data, &plain); err == nil {
		*t = Plain(plain)
		return nil
	}
	var in textJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("decoding lang.Text: %w", err)
	}
	*t = Text{english: in.English, one: in.One, plural: in.Plural, context: in.Context, plain: in.Plain}
	if in.Count != nil {
		t.count = in.Count.value()
	}
	for _, arg := range in.Args {
		t.args = append(t.args, arg.value())
	}
	return nil
}
