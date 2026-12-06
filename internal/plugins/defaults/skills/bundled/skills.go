package bundled

import (
	_ "embed"
	"io/fs"
	"os"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	bundledconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/bundled/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The bundled skills, category folders of skill folders, packed with their executable bits
//
//go:embed bundled.tar.zst
var archive []byte

type source struct {
	files fs.FS
}

func registerSkills(registry *skills.Registry) {
	registry.Register(source{files: skills.Archive(archive)})
}

// Sources returns the bundled skills, or the skills in the folder set by the profile's bundled skills path instead. It returns nil when
// that path is not a folder
func (s source) Sources(cfg *config.Config) []skills.Source {
	if dir := strings.TrimSpace(cfg.GetString(bundledconfig.Path)); dir != "" {
		if !fsx.IsDir(dir) {
			return nil
		}
		return []skills.Source{{Name: "bundled", Kind: skills.Seeded, Files: os.DirFS(dir), Dir: dir}}
	}
	return []skills.Source{{Name: "bundled", Kind: skills.Seeded, Files: s.files}}
}
