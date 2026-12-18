// Package lang manages the UI display language, casing, and text direction.
package lang

import (
	"strings"
	"sync/atomic"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
)

// window stores the active UI language (defaults to English).
var window atomic.Pointer[base.Language]

// version increments on language or key namer updates for text cache invalidation.
var version atomic.Uint64

// Version returns the monotonic counter of language and key-namer updates.
func Version() uint64 { return version.Load() }

// Use sets the active UI language to l.
func Use(l *base.Language) {
	window.Store(l)
	version.Add(1)
}

// Window returns the active UI language, defaulting to base.English.
func Window() *base.Language {
	if l := window.Load(); l != nil {
		return l
	}
	return base.English()
}

// T translates english into the UI language and expands {key:action.id} placeholders.
func T(english string, args ...any) string { return Keys(Window().T(english, args...)) }

// N translates a pluralized message for count and expands {key:action.id} placeholders.
func N(count any, one, other string, args ...any) string {
	return Keys(Window().N(count, one, other, args...))
}

// As translates english with a disambiguating context and expands {key:action.id} placeholders.
func As(context, english string, args ...any) string {
	return Keys(Window().As(context, english, args...))
}

// Say translates a base.Text and expands {key:action.id} placeholders.
func Say(text base.Text) string { return Keys(Window().Say(text)) }

// Error formats err for display in the UI language.
func Error(err error) string { return Window().Error(err) }

// Reason formats a failed RPC error in the UI language, returning service messages directly.
func Reason(err error) string { return rpcerr.In(Window(), err) }

// Errorf constructs a translatable error with an English format string.
func Errorf(english string, args ...any) error { return base.Errorf(english, args...) }

// Copy returns a localized registry string by kind:id:field, falling back to english.
func Copy(kind, id, field, english string) string {
	return Keys(Window().Copy(kind+":"+id+":"+field, english))
}

// Upper uppercases text using the UI language's locale rules (e.g. dotted I in Turkish).
func Upper(text string) string { return Window().Upper(text) }

// RightToLeft reports whether the UI language is written right-to-left.
func RightToLeft() bool { return Window().RightToLeft() }

// keyNamer resolves action IDs to display key names for {key:action.id} expansion.
var keyNamer atomic.Pointer[func(id string) string]

// InstallKeys registers the key-name resolver for {key:action.id} placeholders.
func InstallKeys(name func(id string) string) {
	keyNamer.Store(&name)
	version.Add(1)
}

// Keys replaces {key:action.id} placeholders in text using the registered keyNamer.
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
