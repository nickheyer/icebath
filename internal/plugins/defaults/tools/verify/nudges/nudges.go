package nudges

import (
	"path/filepath"
	"slices"
	"strings"

	verifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
)

// Values of Check, as its setting names them: everywhere but in chat apps, always, never
const (
	Auto = verifyconfig.Auto
	On   = verifyconfig.On
	Off  = verifyconfig.Off
)

// Kinds of changed files that ask for a check, as Files to check names them: code, configuration, and prose such as documentation
const (
	Code   = verifyconfig.KindCode
	Config = verifyconfig.KindConfig
	Prose  = verifyconfig.KindProse
)

var (
	// Files of prose, by extension, and by name for those without one
	proseExtensions = []string{".md", ".markdown", ".mdx", ".rst", ".txt", ".text", ".adoc", ".asciidoc", ".org", ".log", ".csv", ".tsv"}
	proseNames      = []string{"license", "licence", "notice", "authors", "contributors", "changelog", "codeowners"}
	// Files of settings, by extension, and by name for those whose name says it
	settingsExtensions = []string{".json", ".jsonc", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".env", ".properties", ".xml", ".plist"}
	settingsNames      = []string{"dockerfile", "makefile", "procfile", ".env", ".editorconfig", ".gitignore", ".gitattributes"}
)

// Kind of a changed file, as Files to check names it: prose, configuration, otherwise code
func Kind(path string) string {
	ext, name := strings.ToLower(filepath.Ext(path)), strings.ToLower(filepath.Base(path))
	switch {
	case slices.Contains(proseExtensions, ext) || ext == "" && slices.Contains(proseNames, name):
		return Prose
	case slices.Contains(settingsExtensions, ext) || slices.Contains(settingsNames, name):
		return Config
	}
	return Code
}

// Whether a turn's end is sent back to check its work as Check says, a chat app's sessions left out of automatic
func Checking(mode string, chatApp bool) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case On:
		return true
	case Auto:
		return !chatApp
	}
	return false
}

// The changed files that ask for a check, each once in order, of the kinds Files to check names
func Due(changed, kinds []string) []string {
	var out []string
	for _, path := range changed {
		if path != "" && slices.Contains(kinds, Kind(path)) && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// The instruction the agent is told: the project's own words over the user's over the built-in ones, those of no words skipped
func Words(project, own, builtIn string) string {
	for _, words := range []string{project, own} {
		if words = strings.TrimSpace(words); words != "" {
			return words
		}
	}
	return builtIn
}
