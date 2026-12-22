package references

import "strings"

// rangeSuffix matches a trailing :line or :start-end suffix, which Parse would read as a line range.
var rangeSuffix = lazyRegexp(`:[0-9]+(-[0-9]+)?$`)

// Written writes path as a reference of prefix, such as "@file:" or "@folder:", so that Parse reads the same path back: bare when
// nothing in it ends a reference, else between the first of the quote marks it does not hold, else with its spaces escaped. It
// returns "" for an empty path.
func Written(prefix, path string) string {
	if path == "" {
		return ""
	}
	if !strings.ContainsAny(path, " \t\r\n()[]{}<>"+quotes) && !strings.ContainsAny(path[len(path)-1:], trailing) &&
		!rangeSuffix().MatchString(path) {
		return prefix + path
	}
	for _, mark := range quotes {
		if !strings.ContainsRune(path, mark) {
			return prefix + string(mark) + path + string(mark)
		}
	}
	return prefix + strings.ReplaceAll(path, " ", `\ `)
}
