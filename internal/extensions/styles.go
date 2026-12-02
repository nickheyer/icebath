package extensions

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Color theme an extension ships: the extension, its name and the text of its file
type Style struct {
	Extension string
	Name      string
	Data      []byte
}

// Color themes the extensions of the profile that are on ship, each file read again only once it changed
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
	// Styles of extensions turned off or gone are let go of
	h.styles.keep(Folder(cfg), read)
	return out
}

// Name of a style by its file, when the file gives none
func styleName(file string) string {
	return strings.TrimSuffix(path.Base(filepath.ToSlash(file)), path.Ext(file))
}
