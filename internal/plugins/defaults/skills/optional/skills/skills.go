package skills

import (
	"bytes"
	_ "embed"
	"io/fs"
	"os"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	optionalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/optional/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Embedded archive of official optional skills organized by category.
//
//go:embed optional.tar.zst
var archive []byte

// Packed returns a copy of the embedded optional skills archive.
func Packed() []byte {
	return bytes.Clone(archive)
}

type source struct {
	files fs.FS
}

func Register(registry *skills.Registry) {
	registry.Register(source{files: skills.Archive(archive)})
}

// Ships reports that the official optional skills are only ever offered.
func (source) Ships(kind skills.Kind) bool {
	return kind == skills.Offered
}

// Sources returns official optional skills from the configured folder (or nil if missing), falling back to the built-in archive.
func (s source) Sources(cfg *config.Config) []skills.Source {
	if dir := strings.TrimSpace(cfg.GetString(optionalconfig.Path)); dir != "" {
		if !fsx.IsDir(dir) {
			return nil
		}
		return []skills.Source{{Name: "official", Kind: skills.Offered, Files: os.DirFS(dir), Dir: dir}}
	}
	return []skills.Source{{Name: "official", Kind: skills.Offered, Files: s.files}}
}
