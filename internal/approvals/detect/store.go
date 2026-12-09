package detect

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// The icebath home and what in it the rules guard, in the spellings the home fold leaves: ~/.icebath, $home/.icebath and $icebath_home,
// matched on lowered text
const (
	// The icebath home itself
	homeRoot = `(?:~/\.icebath|(?:\$home|\$\{home\})/\.icebath|(?:\$icebath_home|\$\{icebath_home\}))`
	// End of a path word: an optional closing quote, then a blank, a quote, a separator, a redirect, a parenthesis or the end
	pathWordEnd = `["']?(?=[\s"'` + "`" + `;|&<>()]|$)`
	// Folder of a profile's own files: the home, or a named profile below it, which has its own config.yaml and .env
	homeDir = `(?:~\/\.icebath/|(?:\$home|\$\{home\})/\.icebath/|(?:\$icebath_home|\$\{icebath_home\})/)(?:profiles/[^/\s"'` + "`" +
		`]+/)?`
	// A profile's .env, or the .op.env its 1Password service account token is read from, which reaches every secret the account can
	icebathEnv = homeDir + `(?:\.op)?\.env\b`
	// A profile's config.yaml, which holds the approval policy and takes effect in the middle of a session once written
	icebathConfig = homeDir + `config\.yaml\b`
)

var (
	// A store, its SQLite sidecar such as state.db-wal, or any path inside a folder store such as sessions/x.jsonl
	storeFile = storePattern(false)
	// A store as the target of an overwrite: a credential folder with anything in it, but sessions/ only as the folder itself, so a new
	// transcript written into it stays clean
	storeRoot = storePattern(true)
	// The icebath home itself, the folder of its profiles or one profile's folder, each also as everything in it: ~/.icebath, ~/.icebath/,
	// ~/.icebath/* and ~/.icebath/profiles/work/
	homeBare = homeRoot + `(?:/profiles(?:/[^/\s"'` + "`" + `]+)?)?/?\*?` + pathWordEnd
	// A store or the home itself
	storePath = `(?:` + storeFile + `|` + homeBare + `)`
)

// Pattern of the stores of config.ProtectedStores below the icebath home or below any profile's folder in it, as every profile, the
// default one too, keeps its own: each store, the -wal, -shm and -journal sidecars of a SQLite store, and any path inside a folder store,
// up to the end of the path word. Neighbours such as state.db.bak and sessions-old.tar are not stores. With rootOnly, sessions counts
// only as the folder itself
func storePattern(rootOnly bool) string {
	alts := make([]string, len(config.ProtectedStores))
	for i, store := range config.ProtectedStores {
		alts[i] = regexp.QuoteMeta(store)
		switch {
		case strings.HasSuffix(store, ".db"):
			alts[i] += `(?:-wal|-shm|-journal)?`
		case rootOnly && store == "sessions":
			alts[i] += `/?`
		default:
			alts[i] += `(?:/[^\s"'` + "`" + `;|&<>()]*)?`
		}
	}
	return homeRoot + `/(?:profiles/[^/\s"'` + "`" + `]+/)?(?:` + strings.Join(alts, "|") + `)` + pathWordEnd
}
