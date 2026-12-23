// Package speak says messages through languages reached every way the guard follows, beside methods by the names of messages that are
// no messages
package speak

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/languages/testdata/guard/monitor"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// A client window that keeps its language in a field
type window struct {
	language *lang.Language
}

// A language with more to it
type wrapped struct {
	*lang.Language
}

// What says a message, which a language satisfies
type speaker interface {
	T(english string, args ...any) string
}

// What takes a purpose by the name of a message, which a language does not satisfy
type purposed interface {
	As(purpose string)
}

func (s *window) files(n int) string {
	return s.language.N(n, "%d file", "%d files", n) // want plural "%d file" "%d files"
}

func opened(ctx context.Context) string {
	return lang.Of(ctx).T("Opened.") // want message "Opened."
}

func spoken(ctx context.Context) string {
	if l, ok := lang.Spoken(ctx); ok {
		return l.As("menu", "Open") // want context "menu" "Open"
	}
	return ""
}

func loose(l *lang.Language, english string) string {
	return l.T(english) // want loose
}

func short(l *lang.Language, n int, name string) string {
	return l.T("%s holds %d files.", name) + // want message "%s holds %d files." ; loose
		l.T("%s holds %*d files.", name, n) + // want message "%s holds %*d files." ; loose
		l.N(n, "One file of %s.", "%d files of %s.", n) + // want plural "One file of %s." "%d files of %s." ; loose
		l.As("state", "%s is off") // want context "state" "%s is off" ; loose
}

func whole(l *lang.Language, n int, name string, rest []any) string {
	return l.T("%s holds %d files.", name, n) + // want message "%s holds %d files."
		l.T("%s holds %*d files.", name, 4, n) + // want message "%s holds %*d files."
		l.T("%[2]s holds %[1]d files.", n, name) + // want message "%[2]s holds %[1]d files."
		l.T("At 70% of the %d files, 100%.", n) + // want message "At 70% of the %d files, 100%."
		l.T("%d%% of %s.", rest...) + // want message "%d%% of %s."
		l.N(n, "One file.", "%d files.", n) // want plural "One file." "%d files."
}

func joined(l *lang.Language, name string) string {
	return l.T("Hello, " + name) // want loose
}

func greeted(l *lang.Language) string {
	const greeting = "Hello"
	return l.T(greeting + ", world.") // want message "Hello, world."
}

func failed(name string) error {
	return lang.Errorf("Can't open %s.", name) // want message "Can't open %s."
}

func expressed(l *lang.Language) string {
	return (*lang.Language).T(l, "Through the method.") // want message "Through the method."
}

func handed(l *lang.Language) func(string, ...any) string {
	return l.T // want loose
}

func through(s speaker) string {
	return s.T("Through an interface.") // want message "Through an interface."
}

func generic[S speaker](s S) string {
	return s.T("Through a type parameter.") // want message "Through a type parameter."
}

func each(languages []*lang.Language) {
	for _, l := range languages {
		l.T("Each.") // want message "Each."
	}
}

func (w wrapped) greet() string {
	return w.T("Wrapped.") // want message "Wrapped."
}

func watched(purpose string, p purposed) string {
	mo := monitor.New()
	mo.As(purpose)
	p.As(purpose)
	return mo.T(purpose)
}

func shadowed(purpose string) {
	lang := monitor.New()
	lang.As(purpose)
}
