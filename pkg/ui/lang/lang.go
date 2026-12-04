// Package lang gives the kit the language of the window it draws in: its words for every text the window shows, its casing and the way
// it is written. One window speaks one language at a time. The server speaks each request's own, never this one
package lang

import (
	"strings"
	"sync/atomic"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
)

// Language the window speaks, English while it has named none
var window atomic.Pointer[base.Language]

// Count of the changes to how text is made: the language and the key namer, which text kept for drawing is kept by
var version atomic.Uint64

// Count of the changes to the language and the key namer so far, so text drawn from them is made again only once it moved
func Version() uint64 { return version.Load() }

// Has the window speak the language from now on
func Use(l *base.Language) {
	window.Store(l)
	version.Add(1)
}

// Language the window speaks, English while it has named none
func Window() *base.Language {
	if l := window.Load(); l != nil {
		return l
	}
	return base.English
}

// A message said in the window's language, its {key:action.id} placeholders naming the keys bound now
func T(english string, args ...any) string { return Keys(Window().T(english, args...)) }

// A message whose words follow a count, said in the window's language
func N(count any, one, other string, args ...any) string {
	return Keys(Window().N(count, one, other, args...))
}

// A message whose English is said two ways, said in the window's language the way the context names
func As(context, english string, args ...any) string {
	return Keys(Window().As(context, english, args...))
}

// The text in the window's language, its {key:action.id} placeholders naming the keys bound now
func Say(text base.Text) string { return Keys(Window().Say(text)) }

// The error as a user reads it in the window's language
func Error(err error) string { return Window().Error(err) }

// An error a user reads, its English as written and its words said in the window's language where Error shows it
func Errorf(english string, args ...any) error { return base.Errorf(english, args...) }

// Registry copy in the window's language: what the language says under the structural name kind:id:field, otherwise under the English
func Copy(kind, id, field, english string) string {
	return Keys(Window().Copy(kind+":"+id+":"+field, english))
}

// The text in capitals by the casing of the window's language, Turkish and Azerbaijani keeping the dot of their i
func Upper(text string) string { return Window().Upper(text) }

// Whether the window's language is written right to left
func RightToLeft() bool { return Window().RightToLeft() }

// Function of the application naming the keys that fire an action, set once its keymap is loaded
var keyNamer atomic.Pointer[func(id string) string]

// Sets the function that names the keys of an action for the {key:action.id} placeholders of texts
func InstallKeys(name func(id string) string) {
	keyNamer.Store(&name)
	version.Add(1)
}

// The text with every {key:action.id} placeholder replaced by the keys bound to that action, so a text names a key the way it is bound now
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
