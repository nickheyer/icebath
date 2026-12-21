package app

import (
	"embed"
	"io/fs"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/languages"
)

// Embedded locale catalogs for the terminal UI (kit.yaml and languages.yaml per language alongside domains.yaml).
// Shared English keys resolve to the core catalog translation (see DESIGN.md section 6).
//
//go:embed locales
var files embed.FS

// bundle caches the parsed embedded locale bundle.
var bundle = sync.OnceValue(func() *languages.Bundle { return languages.ReadBundle(files) })

// Locales returns the embedded locale catalogs. The frontend gives them to the harness for the languages registry.
func Locales() fs.FS { return files }
