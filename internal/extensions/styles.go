package extensions

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Style represents a color theme file bundled with an extension.
type Style struct {
	Extension string
	Name      string
	Data      []byte
}

// Styles returns all theme files from enabled extensions in cfg's profile, caching unchanged files.
func (h *Extensions) Styles(cfg *config.Config) []Style {
	var out []Style
	read := map[string]bool{}
	for _, e := range h.Active(cfg) {
		for _, file := range e.Manifest.Styles {
			full := filepath.Join(e.Dir, filepath.FromSlash(file))
			if data, _, ok := h.styles.read(full, func(data []byte) []byte { return data }); ok {
				read[full] = true
				out = append(out, Style{Extension: e.Name, Name: styleName(file), Data: data})
			}
		}
	}
	// Evict styles belonging to disabled or removed extensions.
	h.styles.keep(Folder(cfg), read)
	return out
}

// styleName derives the fallback theme name from a style filename.
func styleName(file string) string {
	return strings.TrimSuffix(path.Base(filepath.ToSlash(file)), path.Ext(file))
}
