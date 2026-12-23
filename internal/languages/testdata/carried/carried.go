// Package carried says the words of a program that runs an icebath server in its own process and carries catalogs for them
package carried

import "github.com/lotekrelay/icebath/v2/pkg/lang"

// Welcome greets someone by name
func Welcome(l *lang.Language, name string) string {
	return l.T("Welcome back, %s.", name)
}

// Saved counts the notes the program saved
func Saved(l *lang.Language, n int) string {
	return l.N(n, "Saved %d note.", "Saved %d notes.", n)
}

// Heading titles the language setting of the program with a word icebath translates as well
func Heading(l *lang.Language) string {
	return l.T("Language")
}
