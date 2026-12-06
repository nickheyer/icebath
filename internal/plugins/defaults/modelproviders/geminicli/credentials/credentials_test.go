package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/scrypt"
)

// A home folder with Gemini CLI's folder in it, and the lookup of its variables
func home(t *testing.T) (string, func(string) string) {
	t.Helper()
	dir := t.TempDir()
	// No keychain of the computer running the test is asked
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "no-bus"))
	if err := os.MkdirAll(filepath.Join(dir, ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, func(name string) string {
		if name == "HOME" {
			return dir
		}
		return ""
	}
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGeminiCLIsCredentialsFileIsRead(t *testing.T) {
	dir, getenv := home(t)
	expiry := time.Now().Add(30 * time.Minute).Truncate(time.Millisecond)
	write(t, filepath.Join(dir, ".gemini", "oauth_creds.json"), []byte(`{"access_token":"ya29.a","refresh_token":"1//r","token_type":"Bearer",
		"expiry_date":`+strings.TrimSpace(jsonNumber(expiry.UnixMilli()))+`,"scope":"x"}`))
	write(t, filepath.Join(dir, ".gemini", "google_accounts.json"), []byte(`{"active":"me@example.com","old":[]}`))
	imported, ok := read(getenv)
	if !ok || imported.Access != "ya29.a" || imported.Refresh != "1//r" || !imported.Expiry.Equal(expiry) || imported.Email != "me@example.com" ||
		!strings.HasSuffix(imported.Where, "oauth_creds.json") {
		t.Errorf("the sign-in read is %+v, %v", imported, ok)
	}
	write(t, filepath.Join(dir, ".gemini", "oauth_creds.json"), []byte(`{"access_token":"ya29.a"}`))
	if _, ok := read(getenv); ok {
		t.Error("a sign-in with no refresh token was read")
	}
}

func jsonNumber(n int64) string {
	data, _ := json.Marshal(n)
	return string(data)
}

func TestGeminiCLIsEncryptedFileIsRead(t *testing.T) {
	dir, getenv := home(t)
	entry, _ := json.Marshal(map[string]any{"serverName": "main-account", "token": map[string]any{"accessToken": "ya29.e", "refreshToken": "1//e",
		"tokenType": "Bearer", "expiresAt": 1765000000000}, "updatedAt": 1765000000000})
	plain, _ := json.Marshal(map[string]map[string]string{"gemini-cli-oauth": {"main-account": string(entry)}})
	key, err := scrypt.Key([]byte("gemini-cli-oauth"), []byte(salt()), 16384, 8, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	iv := []byte("twelve bytes")
	sealed := gcm.Seal(nil, iv, plain, nil)
	body, tag := sealed[:len(sealed)-16], sealed[len(sealed)-16:]
	write(t, filepath.Join(dir, ".gemini", "gemini-credentials.json"), []byte(hex.EncodeToString(iv)+":"+hex.EncodeToString(tag)+":"+
		hex.EncodeToString(body)))
	imported, ok := read(getenv)
	if !ok || imported.Access != "ya29.e" || imported.Refresh != "1//e" || imported.Expiry.UnixMilli() != 1765000000000 {
		t.Errorf("the encrypted sign-in read is %+v, %v", imported, ok)
	}
	write(t, filepath.Join(dir, ".gemini", "gemini-credentials.json"), []byte("00:00:00"))
	if _, ok := read(getenv); ok {
		t.Error("a file that doesn't open was read")
	}
}

func TestGeminiCLIsFolderFollowsItsHomeVariable(t *testing.T) {
	other := t.TempDir()
	getenv := func(name string) string {
		if name == "GEMINI_CLI_HOME" {
			return other
		}
		return "/nowhere"
	}
	if got := folder(getenv); got != filepath.Join(other, ".gemini") {
		t.Errorf("the folder is %q", got)
	}
}

func TestRequestsNameGeminiCLIAndTheProjectAskedFor(t *testing.T) {
	agent := UserAgent("gemini-3-flash")
	if !strings.HasPrefix(agent, "GeminiCLI/0.71.0/gemini-3-flash (") || !strings.HasSuffix(agent, "; icebath)") {
		t.Errorf("the user agent is %q", agent)
	}
	if runtime.GOARCH == "amd64" && !strings.Contains(agent, "; x64;") {
		t.Errorf("the architecture is not Node's name: %q", agent)
	}
	if !strings.Contains(UserAgent(""), "/gemini-2.5-pro (") {
		t.Errorf("the setup's user agent is %q", UserAgent(""))
	}
	env := func(name string) string {
		return map[string]string{"GOOGLE_CLOUD_PROJECT_ID": "from-id"}[name]
	}
	if got := Wanted("  ", env); got != "from-id" {
		t.Errorf("the project of the variables is %q", got)
	}
	if got := Wanted("set-here", env); got != "set-here" {
		t.Errorf("the project of the setting is %q", got)
	}
}
