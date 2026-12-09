// Package lang gives the kit the window language: its words for every text the window shows, its casing and its writing direction. One
// window speaks one language at a time. The server words each request in the request language and never in the window language
package lang

import (
	"strings"
	"sync/atomic"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
)

// window is the window language. It is English until the window selects a language
var window atomic.Pointer[base.Language]

// version counts the changes to the language and the key namer, and the text cached for drawing is keyed by this count
var version atomic.Uint64

// Count of the changes to the language and the key namer so far, so text drawn from them is made again only once it moved
func Version() uint64 { return version.Load() }

// Use makes the window speak the language l
func Use(l *base.Language) {
	window.Store(l)
	version.Add(1)
}

// Window returns the window language, or English until the window selects a language
func Window() *base.Language {
	if l := window.Load(); l != nil {
		return l
	}
	return base.English
}

// T returns a message in the window's language, with each {key:action.id} slot showing the current keys for that action
func T(english string, args ...any) string { return Keys(Window().T(english, args...)) }

// N returns a message in the window's language with words that follow count
func N(count any, one, other string, args ...any) string {
	return Keys(Window().N(count, one, other, args...))
}

// As returns a message in the window's language for an English text with two senses, in the sense that context selects
func As(context, english string, args ...any) string {
	return Keys(Window().As(context, english, args...))
}

// Say returns the text in the window's language, with each {key:action.id} slot showing the current keys for that action
func Say(text base.Text) string { return Keys(Window().Say(text)) }

// Error words the error for a user in the window's language
func Error(err error) string { return Window().Error(err) }

// Reason words a failed call in the window's language. A refusal from a service gives its message alone.
func Reason(err error) string { return rpcerr.In(Window(), err) }

// Errorf makes an error for a user. Its English text stays verbatim, and Error words it in the window's language
func Errorf(english string, args ...any) error { return base.Errorf(english, args...) }

// Registry copy in the window's language: what the language says under the structural name kind:id:field, otherwise under the English
func Copy(kind, id, field, english string) string {
	return Keys(Window().Copy(kind+":"+id+":"+field, english))
}

// Upper writes the text in capitals with the casing rules for the window's language, so Turkish and Azerbaijani keep the dot on their i
func Upper(text string) string { return Window().Upper(text) }

// Whether the window's language is written right to left
func RightToLeft() bool { return Window().RightToLeft() }

// keyNamer points to the application function that returns the keys that fire an action. The application sets it once its keymap is
// loaded
var keyNamer atomic.Pointer[func(id string) string]

// InstallKeys sets the function that returns the key names for an action, which fill the {key:action.id} slots in texts
func InstallKeys(name func(id string) string) {
	keyNamer.Store(&name)
	version.Add(1)
}

// Keys replaces every {key:action.id} slot in the text with the keys bound to that action, so a text shows the current binding for each
// key
func Keys(text string) string {
	name := keyNamer.Load()
	if name == nil || !strings.Contains(text, "{key:") {
		return text
	}
	var out strings.Builder
	for {
		start := strings.Index(text, "{key:")
		if start < 0 {
			break
		}
		end := strings.IndexByte(text[start:], '}')
		if end < 0 {
			break
		}
		out.WriteString(text[:start])
		out.WriteString((*name)(text[start+len("{key:") : start+end]))
		text = text[start+end+1:]
	}
	out.WriteString(text)
	return out.String()
}
