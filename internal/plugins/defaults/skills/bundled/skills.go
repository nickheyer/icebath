package bundled

import (
	_ "embed"
	"io/fs"
	"os"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bundledconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/bundled/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Embedded bundled skill archive partitioned by category directories with executable bits preserved.
//
//go:embed bundled.tar.zst
var archive []byte

type source struct {
	files fs.FS
}

func registerSkills(registry *skills.Registry) {
	registry.Register(source{files: skills.Archive(archive)})
}

// Ships reports that the bundled skills are only ever seeded.
func (source) Ships(kind skills.Kind) bool {
	return kind == skills.Seeded
}

// Sources returns either the embedded bundled skills archive or the override directory configured for the profile,
// returning nil if the configured path is not an existing directory.
func (s source) Sources(cfg *config.Config) []skills.Source {
	if dir := strings.TrimSpace(cfg.GetString(bundledconfig.Path)); dir != "" {
		if !fsx.IsDir(dir) {
			return nil
		}
		return []skills.Source{{Name: "bundled", Kind: skills.Seeded, Files: os.DirFS(dir), Dir: dir}}
	}
	return []skills.Source{{Name: "bundled", Kind: skills.Seeded, Files: s.files}}
}
