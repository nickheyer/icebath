package app

import (
	"embed"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
)

// Embedded locale catalogs for the terminal UI (kit.yaml and languages.yaml per language alongside domains.yaml).
// Shared English keys resolve to the core catalog translation (see DESIGN.md section 6).
//
//go:embed locales
var files embed.FS

// bundle caches the parsed embedded locale bundle.
var bundle = sync.OnceValue(func() *languages.Bundle { return languages.ReadBundle(files) })

// words provides the terminal UI's bundled locale catalogs to the languages registry.
type words struct{}

// Packs returns nil because the terminal UI provides only bundled catalogs, not external packs.
func (words) Packs(*config.Config) []languages.Pack { return nil }

func (words) Carried() *languages.Bundle { return bundle() }
