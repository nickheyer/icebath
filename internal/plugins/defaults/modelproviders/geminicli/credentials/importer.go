package credentials

import (
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where Gemini CLI keeps its sign-in: the service and account of its keychain entry and of its encrypted file, and the files in its folder
const (
	keychainService = "gemini-cli-oauth"
	keychainAccount = "main-account"
	credsFile       = "oauth_creds.json"
	encryptedFile   = "gemini-credentials.json"
	accountsFile    = "google_accounts.json"
)

// How long one read of Gemini CLI's sign-in is used before it is read again
const readFor = 30 * time.Second

// Importer reads the sign-in Gemini CLI keeps on this computer: its credentials file, its keychain entry or its encrypted file, the first
// that holds a refresh token, with the account its accounts file names
var Importer = codeassist.Importer{Program: "Gemini CLI", Read: cached(read), Places: places,
	Login: "Sign in with `gemini`, choosing Login with Google, then try again."}

// Folder Gemini CLI keeps its files in: .gemini in GEMINI_CLI_HOME, otherwise in the home folder
func folder(getenv func(string) string) string {
	return filepath.Join(fsx.ExpandFrom(cmp.Or(strings.TrimSpace(getenv("GEMINI_CLI_HOME")), "~"), getenv), ".gemini")
}

func places(getenv func(string) string) []string {
	dir := folder(getenv)
	return []string{fsx.Tilde(filepath.Join(dir, credsFile)), "the keychain entry " + keychainService, fsx.Tilde(filepath.Join(dir, encryptedFile))}
}

// What one read found, and when
type reading struct {
	at       time.Time
	imported codeassist.Imported
	ok       bool
}

// cached reads the sign-in through read once for each folder while a read is fresh
func cached(read func(getenv func(string) string) (codeassist.Imported, bool)) func(getenv func(string) string) (codeassist.Imported, bool) {
	var mu sync.Mutex
	readings := map[string]reading{}
	return func(getenv func(string) string) (codeassist.Imported, bool) {
		key := folder(getenv)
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
	dir := folder(getenv)
	email := activeAccount(filepath.Join(dir, accountsFile))
	if imported, ok := plainFile(filepath.Join(dir, credsFile)); ok {
		imported.Email = cmp.Or(imported.Email, email)
		return imported, true
	}
	if value, found, err := vault.ReadForeign(vault.Foreign{Service: keychainService, Account: keychainAccount,
		Attributes: map[string]string{"service": keychainService, "account": keychainAccount},
		Target:     keychainService + "/" + keychainAccount}); err == nil && found {
		if imported, ok := stored(value); ok {
			imported.Email, imported.Where = cmp.Or(imported.Email, email), "the keychain entry "+keychainService
			return imported, true
		}
	}
	path := filepath.Join(dir, encryptedFile)
	if data, err := os.ReadFile(path); err == nil {
		if plain, err := decrypt(strings.TrimSpace(string(data))); err == nil {
			var vaulted map[string]map[string]string
			if json.Unmarshal(plain, &vaulted) == nil {
				if imported, ok := stored(vaulted[keychainService][keychainAccount]); ok {
					imported.Email, imported.Where = cmp.Or(imported.Email, email), fsx.Tilde(path)
					return imported, true
				}
			}
		}
	}
	return codeassist.Imported{}, false
}

// Sign-in of Gemini CLI's credentials file, the token answer Google gave it with its expiry in milliseconds
func plainFile(path string) (codeassist.Imported, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return codeassist.Imported{}, false
	}
	var creds struct {
		Access  string  `json:"access_token"`
		Refresh string  `json:"refresh_token"`
		Expiry  float64 `json:"expiry_date"`
		ID      string  `json:"id_token"`
	}
	if json.Unmarshal(data, &creds) != nil || strings.TrimSpace(creds.Refresh) == "" {
		return codeassist.Imported{}, false
	}
	imported := codeassist.Imported{Access: strings.TrimSpace(creds.Access), Refresh: strings.TrimSpace(creds.Refresh), Where: fsx.Tilde(path)}
	if creds.Expiry > 0 {
		imported.Expiry = time.UnixMilli(int64(creds.Expiry))
	}
	return imported, true
}

// Sign-in of an entry Gemini CLI keeps in its keychain or encrypted file: its token in camel case with its expiry in milliseconds
func stored(value string) (codeassist.Imported, bool) {
	var entry struct {
		Token struct {
			Access  string  `json:"accessToken"`
			Refresh string  `json:"refreshToken"`
			Expires float64 `json:"expiresAt"`
		} `json:"token"`
	}
	if json.Unmarshal([]byte(value), &entry) != nil || strings.TrimSpace(entry.Token.Refresh) == "" {
		return codeassist.Imported{}, false
	}
	imported := codeassist.Imported{Access: strings.TrimSpace(entry.Token.Access), Refresh: strings.TrimSpace(entry.Token.Refresh)}
	if entry.Token.Expires > 0 {
		imported.Expiry = time.UnixMilli(int64(entry.Token.Expires))
	}
	return imported, true
}

// Account Gemini CLI's accounts file names as the one signed in, empty for none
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

// decrypt opens Gemini CLI's encrypted file, written as iv:tag:ciphertext in hex under AES-256-GCM, its key made with scrypt from Gemini
// CLI's service name and a salt of this computer's name and the user's
func decrypt(content string) ([]byte, error) {
	parts := strings.Split(content, ":")
	if len(parts) != 3 {
		return nil, errors.New("not iv:tag:ciphertext")
	}
	iv, err := hex.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	tag, err := hex.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	sealed, err := hex.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	key, err := scrypt.Key([]byte(keychainService), []byte(salt()), 16384, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, iv, append(sealed, tag...), nil)
}

// Salt of Gemini CLI's encrypted file: this computer's name and the user's name, as Node gives them
func salt() string {
	host, _ := os.Hostname()
	name := ""
	if current, err := user.Current(); err == nil {
		name = current.Username
		// Windows names a user with the domain first, which Node leaves out
		if _, after, found := strings.Cut(name, `\`); found {
			name = after
		}
	}
	return host + "-" + name + "-gemini-cli"
}
