package app

import (
	"embed"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
)

// The terminal app's words for the texts it shows: a folder of domain files for each language, beside the domains file. kit.yaml has the
// words for the kit's texts and languages.yaml the words for the Language screen. A kit text with the same English as an alpha text takes
// alpha's words in that language (DESIGN.md section 6)
//
//go:embed locales
var files embed.FS

// The terminal app's words, read once
var bundle = sync.OnceValue(func() *languages.Bundle { return languages.ReadBundle(files) })

// Carries the terminal app's words to the languages host, which speaks them with its own bundled catalogs
type words struct{}

// Packs returns nil: the terminal app brings its own words and no language pack
func (words) Packs(*config.Config) []languages.Pack { return nil }

func (words) Carried() *languages.Bundle { return bundle() }
