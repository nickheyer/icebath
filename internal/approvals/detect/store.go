package detect

import (
	"regexp"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Folded icebath home paths (~/.icebath, $home/.icebath, $icebath_home) matched against lowercased text.
const (
	// Folded icebath home root.
	homeRoot = `(?:~/\.icebath|(?:\$home|\$\{home\})/\.icebath|(?:\$icebath_home|\$\{icebath_home\}))`
	// Path word terminator: optional closing quote followed by whitespace, delimiter, or end of string.
	pathWordEnd = `["']?(?=[\s"'` + "`" + `;|&<>()]|$)`
	// Profile directory prefix under the root or a named profile.
	homeDir = `(?:~\/\.icebath/|(?:\$home|\$\{home\})/\.icebath/|(?:\$icebath_home|\$\{icebath_home\})/)(?:profiles/[^/\s"'` + "`" +
		`]+/)?`
	// Profile .env or 1Password .op.env token file.
	icebathEnv = homeDir + `(?:\.op)?\.env\b`
	// Profile config.yaml holding approval policy settings.
	icebathConfig = homeDir + `config\.yaml\b`
	// Settings file of the icebath folder or of a profile, folded or spelled the Windows way: config.yaml holds the approval rules and
	// every other server setting, the keys files hold the server's password and the credentials, and service/server.vbs is the program
	// the Windows scheduled task of the folder runs.
	icebathSettings = `(?:` + homeDir + `|\bappdata[\\/](?:local|roaming)[\\/]icebath[\\/](?:profiles[\\/][^\\/\s"'` + "`" + `]+[\\/])?)` +
		`(?:config\.yaml|(?:\.op)?\.env|service[\\/]server\.vbs)(?![\w.-])`
)

var (
	// Protected store path, SQLite sidecars (-wal/-shm/-journal), or files inside a protected store directory.
	storeFile = storePattern(false)
	// Store path targeted by overwrites (sessions/ only matches the directory itself so transcripts inside can be written).
	storeRoot = storePattern(true)
	// Icebath home root, profiles directory, or individual profile directory (with optional trailing slash or glob).
	homeBare = homeRoot + `(?:/profiles(?:/[^/\s"'` + "`" + `]+)?)?/?\*?` + pathWordEnd
	// Protected store or home directory.
	storePath = `(?:` + storeFile + `|` + homeBare + `)`
)

// storePattern matches config.ProtectedStores paths under the icebath home or any profile subdirectory.
// When rootOnly is true, sessions matches only the directory itself.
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
