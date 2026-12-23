package nudges

import (
	"path/filepath"
	"slices"
	"strings"

	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
)

// Reminder trigger modes.
const (
	Auto = verifyconfig.Auto
	On   = verifyconfig.On
	Off  = verifyconfig.Off
)

// File categories for verification checks.
const (
	Code   = verifyconfig.KindCode
	Config = verifyconfig.KindConfig
	Prose  = verifyconfig.KindProse
)

var (
	// Prose file extensions and exact filenames.
	proseExtensions = []string{".md", ".markdown", ".mdx", ".rst", ".txt", ".text", ".adoc", ".asciidoc", ".org", ".log", ".csv", ".tsv"}
	proseNames      = []string{"license", "licence", "notice", "authors", "contributors", "changelog", "codeowners"}
	// Configuration file extensions and exact filenames.
	settingsExtensions = []string{".json", ".jsonc", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".env", ".properties", ".xml", ".plist"}
	settingsNames      = []string{"dockerfile", "makefile", "procfile", ".env", ".editorconfig", ".gitignore", ".gitattributes"}
)

// Kind classifies path as Prose, Config, or Code.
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

// Checking reports whether stop-time verification reminders should run for mode and surface.
func Checking(mode string, chatApp bool) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case On:
		return true
	case Auto:
		return !chatApp
	}
	return false
}

// Due returns sorted, deduplicated files from changed that match kinds.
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

// Words selects the active verification prompt: project override, user setting, or built-in default.
func Words(project, own, builtIn string) string {
	for _, words := range []string{project, own} {
		if words = strings.TrimSpace(words); words != "" {
			return words
		}
	}
	return builtIn
}
