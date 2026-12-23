package extensionsdk

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// LocalePack registers a directory of YAML translation catalogs or per-language YAML files.
// Plurals are keyed as "<singular> ⟨plural⟩ <plural>" with "one" and "other" forms:
//
//	"Saved %d notes.": "%d notes gespeichert."
//	"One note ⟨plural⟩ %d notes":
//	  one: "Eine Notiz"
//	  other: "%d Notizen"
//
// Adding full new languages requires the languages kind grant:
//
//	grants:
//	  kinds: [languages]
//
// Example LocalePack embedded into the extension binary and extracted to its data directory:
//
//	//go:embed words
//	var words embed.FS
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			dir := filepath.Join(host.Info().Data, "words")
//			os.RemoveAll(dir)
//			if err := os.CopyFS(dir, words); err != nil {
//				return err
//			}
//			_, err := host.Register(extensionsdk.LocalePack{Dir: filepath.Join(dir, "words"),
//				Endonyms: map[string]string{"sw": "Kiswahili"}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type LocalePack struct {
	Dir      string
	Endonyms map[string]string
	RTL      []string
}

// hasDrivePrefix reports whether s starts with an ASCII Windows drive prefix like "C:".
func hasDrivePrefix(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z'))
}

func (l LocalePack) bind() (*binding, error) {
	given := strings.TrimSpace(l.Dir)
	dir := path.Clean(filepath.ToSlash(given))
	if !filepath.IsAbs(given) && (given == "" || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || path.IsAbs(dir) ||
		filepath.VolumeName(given) != "" || hasDrivePrefix(given)) {
		return nil, fmt.Errorf("language pack directory %q must be inside the extension or data directory", l.Dir)
	}
	if filepath.IsAbs(given) {
		dir = filepath.Clean(given)
	}
	spec := &protocolv1.LocalePack{Dir: dir, Endonyms: maps.Clone(l.Endonyms), Rtl: l.RTL}
	return &binding{noun: "language pack", key: dir, spec: spec, serve: func(_ context.Context, request proto.Message) (proto.Message, error) {
		return nil, unserved("language pack", dir, request)
	}}, nil
}
