package skills

import (
	"bytes"
	_ "embed"
	"io/fs"
	"os"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	optionalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/optional/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The official optional skills, category folders of skill folders, packed with their executable bits
//
//go:embed optional.tar.zst
var archive []byte

// The archive of the official optional skills as icebath ships it, the very file icebath.app publishes for the hub of every build to read
// the skills newer than itself from
func Packed() []byte {
	return bytes.Clone(archive)
}

type source struct {
	files fs.FS
}

func Register(registry *skills.Registry) {
	registry.Register(source{files: skills.Archive(archive)})
}

// Sources returns the official optional skills from the folder set in the profile's Optional setting, or nil when that folder is missing.
// Without that setting, the skills come from the built-in archive
func (s source) Sources(cfg *config.Config) []skills.Source {
	if dir := strings.TrimSpace(cfg.GetString(optionalconfig.Path)); dir != "" {
		if !fsx.IsDir(dir) {
			return nil
		}
		return []skills.Source{{Name: "official", Kind: skills.Offered, Files: os.DirFS(dir), Dir: dir}}
	}
	return []skills.Source{{Name: "official", Kind: skills.Offered, Files: s.files}}
}
