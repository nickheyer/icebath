package lang

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"golang.org/x/text/feature/plural"
)

// A text icebath says to a person: the English it is written in at its site and its arguments, said in a user's language where it
// reaches them. Its English is its name: a catalog of a language holds the language's words under it. The zero Text says nothing
type Text struct {
	// The format as written, the other form of a text whose words follow a count
	english string
	// The form for one, and the count that picks the form, of a text whose words follow a count
	one    string
	count  any
	plural bool
	// Word that tells apart two ways one English is said, empty for the one way
	context string
	// Data that reads the same in every language, never formatted
	plain bool
	args  []any
}

// A message: its English as a format of fmt verbs (%s, %d, %[2]s) and its arguments. An argument that is a Text, an Arg or an error is
// said in the language the message is said in, written with %s or %v. Any other is data and is written as fmt writes it
func T(english string, args ...any) Text {
	return Text{english: english, args: args}
}

// A message whose words follow a count, such as one session and three sessions: the count picks the form by the plural rules of the
// language it is said in, one and other being the English forms. The count is not an argument unless it is given among the args too
func N(count any, one, other string, args ...any) Text {
	return Text{english: other, one: one, count: count, plural: true, args: args}
}

// A message whose English is said two ways, such as Off as a state and as a command: a lower case word chosen at the site tells this way
// apart from the others, so a language says each its own way
func As(context, english string, args ...any) Text {
	return Text{english: english, context: context, args: args}
}

// Data that reads the same in every language, such as a path or a name a user gave, where a text is asked for
func Plain(text string) Text {
	return Text{english: text, plain: true}
}

// Marks a key is read back by, which no English, form or context of a site holds: the opening and closing marks of a context at the end
// of a key, and the mark between the one and the other form of a text whose words follow a count. A text of any number of lines is never
// taken for a plural, as only the mark makes one
const (
	ContextOpen  = " ⟨"
	ContextClose = "⟩"
	PluralMark   = " ⟨plural⟩ "
)

// Whether a text holds a character the marks of a key are made of, which no English, form or context of a site may hold, as a key made of
// it would read back as another
func Marked(text string) bool { return strings.ContainsAny(text, "⟨⟩") }

// Key a catalog keeps the text's words under: its English. The English one form, the plural mark and the other form of a text whose
// words follow a count. The English and its context in the marks of a context for a text said with one. Empty for data. Parts reads it
// back
func (t Text) Key() string {
	return Key(t.english, t.one, t.context, t.plural, t.plain)
}

// Key of a text with the English, the one form of a plural, the context, whether it is a plural and whether it is data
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

// What a key stands for, as Key made it: its English, the other form of a plural. The one form and whether it is a plural. The context of
// a text said with one. A key with no mark is its English whatever it holds, line breaks among them
func Parts(key string) (english, one, context string, plural bool) {
	if one, other, ok := strings.Cut(key, PluralMark); ok {
		return other, one, "", true
	}
	if at := strings.LastIndex(key, ContextOpen); at >= 0 && strings.HasSuffix(key, ContextClose) {
		return key[:at], "", key[at+len(ContextOpen) : len(key)-len(ContextClose)], false
	}
	return key, "", "", false
}

// Whether the text says nothing
func (t Text) Empty() bool { return t.english == "" && t.one == "" }

// The text in English, as its site writes it, every argument said in English too
func (t Text) String() string { return English.Say(t) }

// The text said in the language: the language's own words under its key where a layer of the language holds them, otherwise the English;
// every argument said in the language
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
		if t.plural && English.form(t.count, true) == plural.One {
			format = t.one
		}
	}
	return formatted(format, said(l, t.args))
}

// The arguments as the language says them: texts, forms and errors in it, data as it is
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

// formatted formats the arguments. It writes %w as %v because the message already has the wrapped error's text, and writes every percent
// sign that does not start a placeholder the way fmt writes a literal percent, so "70% of" stays 70% of in English and in every language's
// translation. The format gets only the arguments up to the last argument that its placeholders use, including those that its widths and
// precisions read, so a form that leaves out the last arguments, such as a plural form without a count (Arabic's forms for one and two),
// shows only its words instead of fmt's extra-argument mark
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

// An error a user reads: a message said in their language where it reaches them, and the errors its %w verbs wrap behind it. Its
// Error is the English
type Error struct {
	text    Text
	wrapped []error
}

// Errorf returns an error for the user: a full sentence that says what happened and what to do, formatted like fmt.Errorf. Each %w wraps
// its argument, which errors.Is and errors.As then find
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

// The English of the error
func (e *Error) Error() string { return e.text.String() }

// The errors the message wraps
func (e *Error) Unwrap() []error { return e.wrapped }

// The message of the error, which a user's language says
func (e *Error) Text() Text { return e.text }

// Errors of the chain of err, outermost first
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

// How a text is kept on disk: its English and arguments, so it is said again later in whatever language reads it
type textJSON struct {
	English string    `json:"english,omitempty"`
	One     string    `json:"one,omitempty"`
	Count   *argJSON  `json:"count,omitempty"`
	Plural  bool      `json:"plural,omitempty"`
	Context string    `json:"context,omitempty"`
	Plain   bool      `json:"plain,omitempty"`
	Args    []argJSON `json:"args,omitempty"`
}

// One argument of a text kept on disk, by its kind
type argJSON struct {
	S *string  `json:"s,omitempty"`
	I *int64   `json:"i,omitempty"`
	U *uint64  `json:"u,omitempty"`
	F *float64 `json:"f,omitempty"`
	B *bool    `json:"b,omitempty"`
	T *Text    `json:"t,omitempty"`
	A *Arg     `json:"a,omitempty"`
}

// The argument as it is kept: a text, a form, a number, a truth or text, an error by its message or its English, anything else as fmt
// writes it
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

// The argument kept on disk, as it was given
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

func (t *Text) UnmarshalJSON(data []byte) error {
	// A text kept as a string is data that reads the same in every language
	var plain string
	if err := json.Unmarshal(data, &plain); err == nil {
		*t = Plain(plain)
		return nil
	}
	var in textJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("reading a kept text: %w", err)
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
