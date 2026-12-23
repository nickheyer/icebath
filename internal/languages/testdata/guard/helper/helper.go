// Package helper hands languages to packages that do not import the language library themselves
package helper

import "github.com/lotekrelay/icebath/v2/pkg/lang"

// Holds a language for another package
type Holder struct {
	Speaking *lang.Language
}

// Language helpers speak
func Language() *lang.Language {
	return lang.English()
}
