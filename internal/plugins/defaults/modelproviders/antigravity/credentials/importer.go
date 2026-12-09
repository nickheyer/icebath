package credentials

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	_ "modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Where Antigravity keeps its sign-in: the keyring entry and token files of its CLI, and the state database of its IDE
const (
	keyringService = "gemini"
	keyringAccount = "antigravity"
	// Keys of the IDE's state database that hold the sign-in: the present one and the one of releases before 1.16.5
	unifiedKey = "antigravityUnifiedStateSync.oauthToken"
	legacyKey  = "jetskiStateSync.agentManagerInitState"
	// Key of the entry of the unified state that holds the token
	sentinelKey = "oauthTokenInfoSentinelKey"
)

// Token files of Antigravity's CLI in its folder, the present name first
var tokenFiles = []string{"jetski-standalone-oauth-token", "antigravity-oauth-token"}

// Names of Antigravity's IDE, whose folders hold its state
var products = []string{"Antigravity", "Antigravity IDE"}

// How long one read of Antigravity's sign-in is used before it is read again
const readFor = 30 * time.Second

// Importer reads the sign-in Antigravity keeps on this computer: its CLI's keyring entry or token file, or its IDE's state, the first that
// holds a refresh token
var Importer = codeassist.Importer{Program: "Antigravity", Read: cached(read), Places: places,
	Login: "Sign in to Antigravity, or run `agy` and sign in, then try again."}

// Folder of the Google programs' files: .gemini in the home folder
func gemini(getenv func(string) string) string {
	return filepath.Join(fsx.ExpandFrom("~", getenv), ".gemini")
}

// Folder Antigravity's CLI keeps its files in: ANTIGRAVITY_CONFIG_DIR, otherwise antigravity-cli in .gemini
func cliFolder(getenv func(string) string) string {
	if dir := strings.TrimSpace(getenv("ANTIGRAVITY_CONFIG_DIR")); dir != "" {
		return fsx.ExpandFrom(dir, getenv)
	}
	return filepath.Join(gemini(getenv), "antigravity-cli")
}

// Token files the CLI and the hub keep, in the order they are read
func files(getenv func(string) string) []string {
	var out []string
	for _, name := range tokenFiles {
		out = append(out, filepath.Join(cliFolder(getenv), name))
	}
	return append(out, filepath.Join(gemini(getenv), "antigravity", "antigravity-oauth-token"))
}

// State databases of the IDE, for each of its names
func databases(getenv func(string) string) []string {
	var base string
	switch runtime.GOOS {
	case "darwin":
		base = filepath.Join(fsx.ExpandFrom("~", getenv), "Library", "Application Support")
	case "windows":
		base = strings.TrimSpace(getenv("APPDATA"))
	default:
		base = cmp.Or(strings.TrimSpace(getenv("XDG_CONFIG_HOME")), filepath.Join(fsx.ExpandFrom("~", getenv), ".config"))
	}
	if base == "" {
		return nil
	}
	var out []string
	for _, product := range products {
		out = append(out, filepath.Join(base, product, "User", "globalStorage", "state.vscdb"))
	}
	return out
}

func places(getenv func(string) string) []string {
	out := []string{"the keyring entry " + keyringService + "/" + keyringAccount}
	for _, path := range append(files(getenv), databases(getenv)...) {
		out = append(out, fsx.Tilde(path))
	}
	return out
}

// What one read found, and when
type reading struct {
	at       time.Time
	imported codeassist.Imported
	ok       bool
}

// cached reads the sign-in through read once for each home folder while a read is fresh
func cached(read func(getenv func(string) string) (codeassist.Imported, bool)) func(getenv func(string) string) (codeassist.Imported, bool) {
	var mu sync.Mutex
	readings := map[string]reading{}
	return func(getenv func(string) string) (codeassist.Imported, bool) {
		key := cliFolder(getenv) + "\x00" + strings.Join(databases(getenv), "\x00")
		mu.Lock()
		defer mu.Unlock()
		if last, ok := readings[key]; ok && time.Since(last.at) < readFor {
			return last.imported, last.ok
		}
		imported, ok := read(getenv)
		readings[key] = reading{at: time.Now(), imported: imported, ok: ok}
		return imported, ok
	}
}

func read(getenv func(string) string) (codeassist.Imported, bool) {
	email := activeAccount(filepath.Join(gemini(getenv), "google_accounts.json"))
	found := func(imported codeassist.Imported, where string) (codeassist.Imported, bool) {
		imported.Email, imported.Where = cmp.Or(imported.Email, email), where
		return imported, true
	}
	if value, ok, err := vault.ReadForeign(vault.Foreign{Service: keyringService, Account: keyringAccount,
		Attributes: map[string]string{"service": keyringService, "username": keyringAccount},
		Target:     keyringService + ":" + keyringAccount}); err == nil && ok {
		if imported, ok := tokenJSON([]byte(unwrapKeyring(value))); ok {
			return found(imported, "the keyring entry "+keyringService+"/"+keyringAccount)
		}
	}
	for _, path := range files(getenv) {
		if data, err := os.ReadFile(path); err == nil {
			if imported, ok := tokenJSON(data); ok {
				return found(imported, fsx.Tilde(path))
			}
		}
	}
	for _, path := range databases(getenv) {
		if imported, ok := ideState(path); ok {
			return found(imported, fsx.Tilde(path))
		}
	}
	return codeassist.Imported{}, false
}

// Value of a keyring entry go-keyring wrote on macOS, which wraps it in base64 or hex under a prefix of its own
func unwrapKeyring(value string) string {
	if encoded, ok := strings.CutPrefix(value, "go-keyring-base64:"); ok {
		if data, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			return string(data)
		}
	}
	if encoded, ok := strings.CutPrefix(value, "go-keyring-encoded:"); ok {
		if data, err := hex.DecodeString(encoded); err == nil {
			return string(data)
		}
	}
	return value
}

// Sign-in of a token file or keyring entry of Antigravity's CLI: its token, or the token's fields at its top, with the email it names
func tokenJSON(data []byte) (codeassist.Imported, bool) {
	type token struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expiry  string `json:"expiry"`
	}
	var file struct {
		Token token  `json:"token"`
		Email string `json:"id_token_email"`
		ID    string `json:"id_token"`
		token
	}
	if json.Unmarshal(data, &file) != nil {
		return codeassist.Imported{}, false
	}
	held := file.Token
	if strings.TrimSpace(held.Refresh) == "" {
		held = file.token
	}
	if strings.TrimSpace(held.Refresh) == "" {
		return codeassist.Imported{}, false
	}
	imported := codeassist.Imported{Access: strings.TrimSpace(held.Access), Refresh: strings.TrimSpace(held.Refresh),
		Email: cmp.Or(strings.TrimSpace(file.Email), credentials.Identity(file.ID))}
	if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(held.Expiry)); err == nil {
		imported.Expiry = at
	}
	return imported, true
}

// Sign-in kept in a state database of Antigravity's IDE, read without changing it: the token of its unified state, otherwise the refresh
// token of the state of releases before 1.16.5
func ideState(path string) (codeassist.Imported, bool) {
	if !fsx.Exists(path) {
		return codeassist.Imported{}, false
	}
	uri, err := sqlitex.URI(path, "mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return codeassist.Imported{}, false
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return codeassist.Imported{}, false
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	value := func(key string) []byte {
		var stored string
		if db.QueryRowContext(ctx, "SELECT value FROM ItemTable WHERE key = ?", key).Scan(&stored) != nil {
			return nil
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(stored))
		if err != nil {
			return nil
		}
		return data
	}
	if state := value(unifiedKey); state != nil {
		if imported, ok := unified(state); ok {
			return imported, true
		}
	}
	if state := value(legacyKey); state != nil {
		// The legacy state holds the token's message at field 6, its refresh token at field 3 of that
		if info := field(state, 6); info != nil {
			if refresh := string(field(info, 3)); refresh != "" {
				return codeassist.Imported{Refresh: refresh}, true
			}
		}
	}
	return codeassist.Imported{}, false
}

// Sign-in of the IDE's unified state: entries at field 1, each a key at field 1 and a row at field 2, whose field 1 holds the token
// information in base64: its access token at 1, refresh token at 3, expiry at 4 as seconds at 1 and nanoseconds at 2, and id token at 5
func unified(state []byte) (codeassist.Imported, bool) {
	for _, entry := range fields(state, 1) {
		if string(field(entry, 1)) != sentinelKey {
			continue
		}
		row := field(entry, 2)
		info, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(field(row, 1))))
		if err != nil {
			continue
		}
		imported := codeassist.Imported{Access: string(field(info, 1)), Refresh: string(field(info, 3))}
		if expiry := field(info, 4); expiry != nil {
			seconds, nanos := varint(expiry, 1), varint(expiry, 2)
			if seconds > 0 {
				imported.Expiry = time.Unix(int64(seconds), int64(nanos))
			}
		}
		imported.Email = credentials.Identity(string(field(info, 5)))
		if imported.Refresh != "" {
			return imported, true
		}
	}
	return codeassist.Imported{}, false
}

// The bytes of each length-delimited field of the number in a protobuf message
func fields(message []byte, number protowire.Number) [][]byte {
	var out [][]byte
	for len(message) > 0 {
		num, kind, n := protowire.ConsumeTag(message)
		if n < 0 {
			return out
		}
		message = message[n:]
		if num == number && kind == protowire.BytesType {
			value, m := protowire.ConsumeBytes(message)
			if m < 0 {
				return out
			}
			out = append(out, value)
			message = message[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, kind, message)
		if m < 0 {
			return out
		}
		message = message[m:]
	}
	return out
}

// The bytes of the first length-delimited field of the number, nil for none
func field(message []byte, number protowire.Number) []byte {
	if found := fields(message, number); len(found) > 0 {
		return found[0]
	}
	return nil
}

// The first varint field of the number, 0 for none
func varint(message []byte, number protowire.Number) uint64 {
	for len(message) > 0 {
		num, kind, n := protowire.ConsumeTag(message)
		if n < 0 {
			return 0
		}
		message = message[n:]
		if num == number && kind == protowire.VarintType {
			value, m := protowire.ConsumeVarint(message)
			if m < 0 {
				return 0
			}
			return value
		}
		m := protowire.ConsumeFieldValue(num, kind, message)
		if m < 0 {
			return 0
		}
		message = message[m:]
	}
	return 0
}

// Account the Google programs' accounts file names as the one signed in, empty for none
func activeAccount(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var accounts struct {
		Active string `json:"active"`
	}
	_ = json.Unmarshal(data, &accounts)
	return strings.TrimSpace(accounts.Active)
}
