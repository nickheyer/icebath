package extensionsdk

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Words for languages icebath speaks, of a folder the extension keeps: a folder of YAML catalogs for each language, or one YAML file named
// for the language, laid out as a profile's own catalogs and as the locales folder of a manifest, which needs no code at all. Each catalog
// gives the words of a text by its English, and the forms of a plural by name under its one and its other form apart by " ⟨plural⟩ ":
//
//	"Saved %d notes.": "%d notes gespeichert."
//	"One note ⟨plural⟩ %d notes":
//	  one: "Eine Notiz"
//	  other: "%d Notizen"
//
// Words for a language icebath speaks are taken for texts icebath carries none for alone, such as the titles of the extension's settings;
// a language icebath does not speak is taken whole and spoken once a person picks it, which the manifest grants:
//
//	grants:
//	  kinds: [languages]
//
// Words that keep other placeholders than their English, or other plural forms than their language takes, leave their language out: an
// install whose manifest brings them is refused, and the doctor says why of a pack the code registered. Registered from code, a pack always
// takes the grant, and can be a folder the extension fills as it runs, such as one of its data folder; icebath reads it again once its
// files change. A whole extension that keeps the words it carries in its data folder:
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
	// Folder of the catalogs: inside the extension's folder, relative to it, or inside its data folder
	Dir string
	// What each language of the pack icebath does not speak calls itself, by its id, and the ids of those written right to left;
	// icebath's language data says when unset
	Endonyms map[string]string
	RTL      []string
}

func (l LocalePack) bind() (*binding, error) {
	given := strings.TrimSpace(l.Dir)
	dir := path.Clean(filepath.ToSlash(given))
	if !filepath.IsAbs(given) && (given == "" || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || path.IsAbs(dir)) {
		return nil, fmt.Errorf("language pack folder %q must be inside the extension's folder or its data folder", l.Dir)
	}
	if filepath.IsAbs(given) {
		dir = filepath.Clean(given)
	}
	spec := &protocolv1.LocalePack{Dir: dir, Endonyms: maps.Clone(l.Endonyms), Rtl: l.RTL}
	return &binding{noun: "language pack", key: dir, spec: spec, serve: func(_ context.Context, request proto.Message) (proto.Message, error) {
		return nil, unserved("language pack", dir, request)
	}}, nil
}
