package credentials

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	browserutil "github.com/nickheyer/icebath/v2/pkg/browser"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	anthropicOAuthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	// Bare axios there because the token endpoint 429s claude-code and Mozilla user agents
	anthropicOAuthTokenUserAgent = "axios/1.7.9"
	anthropicOAuthRedirectURI    = "https://console.anthropic.com/oauth/code/callback"
	anthropicOAuthScopes         = "org:create_api_key user:profile user:inference"
	spentRotationMaxTracked      = 64
	spentRotationSidecarComment  = "Non-secret one-way fingerprints of Anthropic OAuth credentials whose rotation was " +
		"consumed server-side but never durably committed. Written by Icebath so sibling " +
		"processes sharing this credential source fail closed instead of replaying a spent " +
		"single-use refresh token."
)

// Live token host first, the console host kept as a fallback
var anthropicOAuthTokenURLs = []string{"https://platform.claude.com/v1/oauth/token", "https://console.anthropic.com/v1/oauth/token"}

// IsAnthropicOAuthToken is true for OAuth and setup tokens, false for the Console API key families
func IsAnthropicOAuthToken(key string) bool {
	if key == "" {
		return false
	}
	for _, p := range []string{"sk-ant-api", "sk-ant-usr", "sk-ant-svc", "sk-ant-admin"} {
		if strings.HasPrefix(key, p) {
			return false
		}
	}
	for _, p := range []string{"sk-ant-", "eyJ", "cc-"} {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// CredentialPersistError is a rotated single use credential that could not be durably committed
type CredentialPersistError struct {
	Path  string
	Cause error
}

func (e *CredentialPersistError) Error() string {
	return fmt.Sprintf("failed to durably persist rotated Anthropic credentials to %s: %v", e.Path, e.Cause)
}

func (e *CredentialPersistError) Unwrap() error { return e.Cause }

// Parsed JSON from the path, nil when missing unreadable or corrupt
func loadJSONIfExists(env PoolEnv, path, what string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			env.log().Debug().Msgf("Failed to read %s: %v", what, err)
		}
		return nil
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		env.log().Debug().Msgf("Failed to read %s: %v", what, err)
		return nil
	}
	return data
}

// Atomic private write whose failure becomes CredentialPersistError
func commitPrivateJSON(env PoolEnv, path string, payload any, what string) error {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err == nil {
		err = fsx.Write(path, raw, 0o600)
	}
	if err != nil {
		env.log().Error().Msgf("Failed to write refreshed %s to %s: %v", what, path, err)
		return &CredentialPersistError{Path: path, Cause: err}
	}
	return nil
}

var (
	spentRotationMu           sync.Mutex
	deadRefreshTokenPrints    = map[string]bool{}
	spentRotationFingerprints []string
)

func spentRotationSidecarPath(sourcePath string) string {
	return filepath.Join(filepath.Dir(sourcePath), filepath.Base(sourcePath)+".icebath-spent-rotations.json")
}

// SpentRotationSourcePath maps a pool entry source to the shared singleton file it borrows from
func SpentRotationSourcePath(env PoolEnv, source string) string {
	switch source {
	case "claude_code":
		return ClaudeCodeCredentialsPath(env)
	}
	return ""
}

// Fingerprints each sidecar holds, by its path, read again once the file changes
var sidecars credentials.Files[map[string]bool]

// Fingerprints the sidecar of the source holds, as last read while the file is as it was then. The caller only reads them
func readSpentRotationSidecar(sourcePath string) map[string]bool {
	if sourcePath == "" {
		return map[string]bool{}
	}
	return sidecars.Read(spentRotationSidecarPath(sourcePath), func() map[string]bool { return loadSpentRotationSidecar(sourcePath) })
}

// Fingerprints the sidecar of the source holds, read now into a set of the caller's own
func loadSpentRotationSidecar(sourcePath string) map[string]bool {
	out := map[string]bool{}
	if sourcePath == "" {
		return out
	}
	raw, err := os.ReadFile(spentRotationSidecarPath(sourcePath))
	if err != nil {
		return out
	}
	var payload map[string]any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &payload) != nil {
		return out
	}
	list, _ := payload["fingerprints"].([]any)
	for _, fp := range list {
		if s, ok := fp.(string); ok && s != "" {
			out[s] = true
		}
	}
	return out
}

// Merges fingerprints into the sidecar, a write failure never masks the process local verdict
func appendSpentRotationSidecar(env PoolEnv, sourcePath string, fingerprints []string) {
	sidecar := spentRotationSidecarPath(sourcePath)
	merged := loadSpentRotationSidecar(sourcePath)
	for _, fp := range fingerprints {
		merged[fp] = true
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > spentRotationMaxTracked*4 {
		keys = keys[len(keys)-spentRotationMaxTracked*4:]
	}
	payload, err := json.MarshalIndent(map[string]any{"version": 1, "comment": spentRotationSidecarComment, "fingerprints": keys}, "", "  ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(sidecar), 0o755)
	}
	if err == nil {
		err = fsx.Write(sidecar, payload, 0o644)
	}
	sidecars.Forget(sidecar)
	if err != nil {
		env.log().Debug().Msgf("Failed to persist spent-rotation fingerprints to %s: %v", sidecar, err)
	}
}

func secretFingerprintOf(secret string) string {
	value := strings.TrimSpace(secret)
	if value == "" {
		return ""
	}
	return FingerprintSecretValue(value)
}

// MarkRotationConsumedUncommitted records the pre rotation pair of a refresh whose replacement never committed
func MarkRotationConsumedUncommitted(sourcePath string, secrets ...string) {
	var recorded []string
	for _, s := range secrets {
		if fp := secretFingerprintOf(s); fp != "" {
			recorded = append(recorded, fp)
		}
	}
	spentRotationMu.Lock()
	for _, fp := range recorded {
		kept := spentRotationFingerprints[:0:0]
		for _, existing := range spentRotationFingerprints {
			if existing != fp {
				kept = append(kept, existing)
			}
		}
		spentRotationFingerprints = append(kept, fp)
		if len(spentRotationFingerprints) > spentRotationMaxTracked {
			spentRotationFingerprints = spentRotationFingerprints[len(spentRotationFingerprints)-spentRotationMaxTracked:]
		}
	}
	spentRotationMu.Unlock()
	if len(recorded) > 0 && sourcePath != "" {
		appendSpentRotationSidecar(PoolEnv{}, sourcePath, recorded)
	}
}

// IsRotationConsumedUncommitted is true when the secret belongs to a rotation that was spent but not committed
func IsRotationConsumedUncommitted(secret, sourcePath string) bool {
	fp := secretFingerprintOf(secret)
	if fp == "" {
		return false
	}
	spentRotationMu.Lock()
	for _, existing := range spentRotationFingerprints {
		if existing == fp {
			spentRotationMu.Unlock()
			return true
		}
	}
	spentRotationMu.Unlock()
	return readSpentRotationSidecar(sourcePath)[fp]
}

// Normalizes a claudeAiOauth payload into the credential record shape
func claudeOAuthRecord(data map[string]any, source string) map[string]any {
	oauth, _ := data["claudeAiOauth"].(map[string]any)
	access := anyString(oauth["accessToken"])
	if access == "" {
		return nil
	}
	expires, _ := anyFloat(oauth["expiresAt"])
	return map[string]any{"accessToken": access, "refreshToken": anyString(oauth["refreshToken"]), "expiresAt": expires, "source": source}
}

var keychainAttrRe = regexp.MustCompile(`(?m)^\s*"acct"<blob>=(?:0x([0-9A-Fa-f]+)\b.*|"(.*)")\s*$`)
var keychainPasswordRe = regexp.MustCompile(`(?m)^password: (?:0x([0-9A-Fa-f]+)\b.*|"(.*)")\s*$`)

// Decodes a security attribute printed as hex or as a raw quoted string
func decodeKeychainAttr(match []string) string {
	if match == nil {
		return ""
	}
	if match[1] != "" {
		raw, err := hex.DecodeString(match[1])
		if err != nil {
			return ""
		}
		return string(raw)
	}
	return match[2]
}

func runSecurity(args []string, stdin string, timeout time.Duration) (string, string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := proc.Helper(ctx, nil, append([]string{"security"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = proc.ExitCode(exitErr.ProcessState)
		err = nil
	}
	return stdout.String(), stderr.String(), code, err
}

// Account and payload of the Claude Code login Keychain item
func findClaudeCodeKeychainItem(env PoolEnv) (string, map[string]any, bool) {
	if runtime.GOOS != "darwin" {
		return "", nil, false
	}
	stdout, stderr, code, err := runSecurity([]string{"find-generic-password", "-s", claudeCodeKeychainService(env), "-g"}, "", 5*time.Second)
	if err != nil || code != 0 {
		return "", nil, false
	}
	account := decodeKeychainAttr(keychainAttrRe.FindStringSubmatch(stdout))
	raw := decodeKeychainAttr(keychainPasswordRe.FindStringSubmatch(stderr))
	if account == "" || raw == "" {
		return "", nil, false
	}
	var payload map[string]any
	if json.Unmarshal([]byte(raw), &payload) != nil || payload == nil {
		return "", nil, false
	}
	return account, payload, true
}

// Longest a read of a Keychain item is used before security runs again: one that found the item, while the login Keychain is as it was then;
// any other, such as of no item, a locked Keychain or a security that timed out, a few seconds, since unlocking the Keychain changes
// nothing a stamp sees
const (
	keychainKeep = time.Minute
	keychainMiss = 5 * time.Second
)

// Payloads read from the Keychain item of each service and the reads under way, so a look at the provider runs security once in a while
// rather than each time, and never twice at once for one item
var keychainRead = struct {
	sync.Mutex
	by      map[string]keychainPayload
	running map[string]chan struct{}
}{by: map[string]keychainPayload{}, running: map[string]chan struct{}{}}

// What one read of a Keychain item found, nil for nothing, with the stamp of the login Keychain it was read under and when
type keychainPayload struct {
	stamp   string
	payload map[string]any
	at      time.Time
}

// Whether the read still stands for the login Keychain with the stamp
func (k keychainPayload) good(stamp string) bool {
	switch {
	case k.stamp != stamp:
		return false
	case k.payload != nil && stamp != "":
		return time.Since(k.at) < keychainKeep
	}
	return time.Since(k.at) < keychainMiss
}

// Version of the login Keychain (fsx.Settled), empty when it can't be read, and whether it was settled: one changed a moment ago may
// change again without its version moving, so a read under it is not kept
func keychainStamp() (string, bool) {
	return fsx.Settled(fsx.ExpandHome(filepath.Join("~", "Library", "Keychains", "login.keychain-db")))
}

// Raw Keychain payload so a refresh write can merge over the existing metadata, read again once the Keychain changed or the read is past
// its time. A read of the same item under way is waited for rather than run again
func readClaudeCodeKeychainPayload(env PoolEnv) map[string]any {
	if runtime.GOOS != "darwin" {
		return nil
	}
	service := claudeCodeKeychainService(env)
	for {
		stamp, settled := keychainStamp()
		keychainRead.Lock()
		if kept, ok := keychainRead.by[service]; ok && settled && kept.good(stamp) {
			keychainRead.Unlock()
			return kept.payload
		}
		if running, ok := keychainRead.running[service]; ok {
			keychainRead.Unlock()
			<-running
			continue
		}
		done := make(chan struct{})
		keychainRead.running[service] = done
		keychainRead.Unlock()
		payload := readKeychainPayload(env, service)
		keychainRead.Lock()
		if settled {
			keychainRead.by[service] = keychainPayload{stamp: stamp, payload: payload, at: time.Now()}
		} else {
			delete(keychainRead.by, service)
		}
		delete(keychainRead.running, service)
		keychainRead.Unlock()
		close(done)
		return payload
	}
}

// Forgets what was read of the Keychain item of the service, once icebath wrote it
func forgetKeychainPayload(service string) {
	keychainRead.Lock()
	delete(keychainRead.by, service)
	keychainRead.Unlock()
}

// Keychain payload of the service as security prints it now
func readKeychainPayload(env PoolEnv, service string) map[string]any {
	stdout, _, code, err := runSecurity([]string{"find-generic-password", "-s", service, "-w"}, "", 5*time.Second)
	if err != nil {
		env.log().Debug().Msg("Keychain: security command not available or timed out")
		return nil
	}
	if code != 0 {
		env.log().Debug().Msgf("Keychain: no entry found for %q", service)
		return nil
	}
	raw := strings.TrimSpace(stdout)
	if raw == "" {
		return nil
	}
	var payload map[string]any
	if json.Unmarshal([]byte(raw), &payload) != nil {
		env.log().Debug().Msg("Keychain: credentials payload is not valid JSON")
		return nil
	}
	return payload
}

// Command line for security -i that updates the Keychain item of the service with the payload hex encoded
func keychainMirrorCommand(account, service string, payload map[string]any) ([]string, string) {
	quoted := func(v string) string {
		return `"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"`
	}
	raw, _ := json.Marshal(payload)
	line := fmt.Sprintf("add-generic-password -U -a %s -s %s -X %s\n", quoted(account), quoted(service), hex.EncodeToString(raw))
	return []string{"security", "-i"}, line
}

func readClaudeCodeCredentialsFromKeychain(env PoolEnv) map[string]any {
	payload := readClaudeCodeKeychainPayload(env)
	if payload == nil {
		return nil
	}
	return claudeOAuthRecord(payload, "macos_keychain")
}

// Variables that move the folder Claude Code keeps its sign-in in: the one of its sign-in alone, then the one of all it keeps
const (
	claudeSecureStorageEnv = "CLAUDE_SECURESTORAGE_CONFIG_DIR"
	claudeConfigEnv        = "CLAUDE_CONFIG_DIR"
)

// Folder Claude Code keeps its sign-in in, found the way Claude Code finds it: CLAUDE_SECURESTORAGE_CONFIG_DIR when set, ~/.claude when it
// is set empty. Else CLAUDE_CONFIG_DIR; else ~/.claude. With the name of a folder of its own, empty for ~/.claude, which the name of its
// Keychain item ends in
func claudeCodeDir(env PoolEnv) (string, string) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		userHome = os.Getenv("HOME")
	}
	home := filepath.Join(userHome, ".claude")
	if dir, ok := env.lookup(claudeSecureStorageEnv); ok {
		if dir == "" {
			return home, ""
		}
		return fsx.ExpandHome(dir), norm.NFC.String(dir)
	}
	if dir := env.getenv(claudeConfigEnv); dir != "" {
		return fsx.ExpandHome(dir), norm.NFC.String(dir)
	}
	return home, ""
}

// ClaudeCodeCredentialsPath is the file Claude Code keeps its sign-in in, in the folder its variables name
func ClaudeCodeCredentialsPath(env PoolEnv) string {
	dir, _ := claudeCodeDir(env)
	return filepath.Join(dir, ".credentials.json")
}

// Name of the Keychain item Claude Code keeps its sign-in in, ending in a hash of the folder its variables name when they name one
func claudeCodeKeychainService(env PoolEnv) string {
	_, own := claudeCodeDir(env)
	if own == "" {
		return "Claude Code-credentials"
	}
	sum := sha256.Sum256([]byte(own))
	return "Claude Code-credentials-" + hex.EncodeToString(sum[:])[:8]
}

// Sign-in records of the files Claude Code keeps its sign-in in, by path, read again once a file changes
var claudeFiles credentials.Files[map[string]any]

// Sign-in record of the file Claude Code keeps its sign-in in, a copy of the caller's own
func readClaudeCodeCredentialsFromFile(env PoolEnv) map[string]any {
	path := ClaudeCodeCredentialsPath(env)
	record := claudeFiles.Read(path, func() map[string]any {
		data := loadJSONIfExists(env, path, path)
		if data == nil {
			return nil
		}
		return claudeOAuthRecord(data, "claude_code_credentials_file")
	})
	if record == nil {
		return nil
	}
	return cloneMap(record)
}

// Forgets what was read of the sign-in of Claude Code, its file and its Keychain item, so it is read again as it is now
func forgetClaudeCode(env PoolEnv) {
	claudeFiles.Forget(ClaudeCodeCredentialsPath(env))
	forgetKeychainPayload(claudeCodeKeychainService(env))
}

// ReadClaudeCodeCredentials reads the borrowed sign-in from Keychain and file, preferring the only valid one
func ReadClaudeCodeCredentials(env PoolEnv) map[string]any {
	if env.Ignores != nil && env.Ignores(claudeCode) {
		return nil
	}
	kc := readClaudeCodeCredentialsFromKeychain(env)
	file := readClaudeCodeCredentialsFromFile(env)
	if kc == nil || file == nil {
		if kc != nil {
			return kc
		}
		return file
	}
	kcValid, fileValid := IsClaudeCodeTokenValid(kc), IsClaudeCodeTokenValid(file)
	if kcValid != fileValid {
		if kcValid {
			return kc
		}
		return file
	}
	kcExp, _ := anyFloat(kc["expiresAt"])
	fileExp, _ := anyFloat(file["expiresAt"])
	if kcExp >= fileExp {
		return kc
	}
	return file
}

// IsClaudeCodeTokenValid is a non expired access token with a 60s buffer, a missing expiry means managed key
func IsClaudeCodeTokenValid(creds map[string]any) bool {
	expires, _ := anyFloat(creds["expiresAt"])
	if expires != 0 {
		return float64(nowFunc().UnixMilli()) < expires-60_000
	}
	return anyString(creds["accessToken"]) != ""
}

// AnthropicOAuthError is a token endpoint rejection carrying the OAuth error code
type AnthropicOAuthError struct {
	Status      int
	Code        string
	Description string
	What        string
}

func (e *AnthropicOAuthError) Error() string {
	verb := map[string]string{"exchange": "finish", "refresh": "renew"}[e.What]
	if verb == "" {
		verb = e.What
	}
	message := fmt.Sprintf("Anthropic refused to %s the sign-in, with HTTP status %d", verb, e.Status)
	if e.Code != "" {
		message += " and the code " + e.Code
	}
	message += "."
	if e.Description != "" {
		message += " It said: " + strs.Sentence(e.Description)
	}
	return message
}

// ReloginRequired is true when the grant is dead (HTTP 401/403 or a terminal OAuth error code).
func (e *AnthropicOAuthError) ReloginRequired() bool {
	return e.Status == 401 || e.Status == 403 || oauthGrantDeadCodes[e.Code]
}

// IsTerminalAnthropicRefreshError is true when retrying the same refresh token cannot succeed
func IsTerminalAnthropicRefreshError(err error) bool {
	var oe *AnthropicOAuthError
	return errors.As(err, &oe) && oe.ReloginRequired()
}

// Client of the token requests: the one given, otherwise one through the proxy and with the authorities of the account's profile
func (env PoolEnv) httpClient() *http.Client {
	if env.HTTP != nil {
		return env.HTTP
	}
	return httpx.Client(env.getenv, 0)
}

// POSTs to the token endpoints in order, returning the last error when all fail
func postAnthropicOAuthToken(env PoolEnv, data []byte, contentType string, timeout time.Duration, what, userAgent string) (map[string]any, error) {
	var lastErr error
	for _, endpoint := range anthropicOAuthTokenURLs {
		ctx, cancel := context.WithTimeout(env.ctx(), timeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("User-Agent", userAgent)
		resp, err := env.httpClient().Do(req)
		if err != nil {
			cancel()
			lastErr = err
			env.log().Debug().Msgf("Anthropic token %s failed at %s: %v", what, endpoint, err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode >= 400 {
			oe := anthropicOAuthHTTPError(resp.StatusCode, body, what)
			lastErr = oe
			env.log().Debug().Msgf("Anthropic token %s failed at %s: %v", what, endpoint, oe)
			if oe.ReloginRequired() {
				break
			}
			continue
		}
		var result map[string]any
		if err := json.Unmarshal(body, &result); err != nil {
			lastErr = err
			env.log().Debug().Msgf("Anthropic token %s failed at %s: %v", what, endpoint, err)
			continue
		}
		return result, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("Anthropic could not %s the sign-in.", map[string]string{"exchange": "finish", "refresh": "renew"}[what])
	}
	return nil, lastErr
}

// Structured rejection of a token endpoint error response, carrying the OAuth error code of its body when readable
func anthropicOAuthHTTPError(status int, body []byte, what string) *AnthropicOAuthError {
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	return &AnthropicOAuthError{Status: status, Code: anyString(payload["error"]), Description: anyString(payload["error_description"]), What: what}
}

// Token endpoint JSON to the access refresh and expires_at_ms state with a 3600s default
func oauthTokenState(result map[string]any, fallbackRefresh string) map[string]any {
	expiresIn, ok := anyFloat(result["expires_in"])
	if !ok {
		expiresIn = 3600
	}
	refresh := anyString(result["refresh_token"])
	if _, has := result["refresh_token"]; !has {
		refresh = fallbackRefresh
	}
	return map[string]any{"access_token": anyString(result["access_token"]), "refresh_token": refresh,
		"expires_at_ms": float64(nowFunc().UnixMilli()) + expiresIn*1000}
}

// RefreshAnthropicOAuthPure refreshes an Anthropic OAuth token without touching local credential files
func RefreshAnthropicOAuthPure(env PoolEnv, refreshToken string, useJSON bool) (map[string]any, error) {
	if refreshToken == "" {
		return nil, errors.New("This sign-in keeps no way to renew itself. Sign in again.")
	}
	payload := map[string]string{"grant_type": "refresh_token", "refresh_token": refreshToken, "client_id": anthropicOAuthClientID}
	var data []byte
	contentType := "application/x-www-form-urlencoded"
	if useJSON {
		data, _ = json.Marshal(payload)
		contentType = "application/json"
	} else {
		form := url.Values{}
		for k, v := range payload {
			form.Set(k, v)
		}
		data = []byte(form.Encode())
	}
	result, err := postAnthropicOAuthToken(env, data, contentType, 10*time.Second, "refresh", anthropicOAuthTokenUserAgent)
	if err != nil {
		return nil, err
	}
	if anyString(result["access_token"]) == "" {
		return nil, errors.New("Anthropic renewed the sign-in without sending a new token. Sign in again.")
	}
	return oauthTokenState(result, refreshToken), nil
}

// Claude Code credential read, pure OAuth refresh and credential write, swapped by tests
var (
	readClaudeCodeCredentialsFn  = ReadClaudeCodeCredentials
	refreshAnthropicOAuthPureFn  = RefreshAnthropicOAuthPure
	writeClaudeCodeCredentialsFn = WriteClaudeCodeCredentials
)

// Refreshes an expired Claude Code token under the path keyed lock, adopting an already rotated one first
func refreshClaudeCodeOAuthToken(env PoolEnv, creds map[string]any) (string, error) {
	refreshTimeout := env.envFloat("ICEBATH_ANTHROPIC_REFRESH_TIMEOUT_SECONDS", 20)
	lockTimeout := time.Duration((refreshTimeout + 5) * float64(time.Second))
	if lockTimeout < AuthLockTimeout {
		lockTimeout = AuthLockTimeout
	}
	credPath := ClaudeCodeCredentialsPath(env)
	unlock, err := env.fileLock(credPath, lockTimeout)
	if err != nil {
		env.log().Debug().Msgf("Failed to acquire Claude Code refresh lock: %v", err)
		return "", err
	}
	defer unlock()
	// Another process may have renewed the sign-in while the lock was waited for, so it is read as it is now
	forgetClaudeCode(env)
	current := readClaudeCodeCredentialsFn(env)
	if current == nil {
		current = map[string]any{}
	}
	currentToken := anyString(current["accessToken"])
	curExp, _ := anyFloat(current["expiresAt"])
	if currentToken != "" && currentToken != anyString(creds["accessToken"]) && curExp > 0 && IsClaudeCodeTokenValid(current) {
		env.log().Debug().Msg("Adopted Claude Code's already-refreshed OAuth token")
		return currentToken, nil
	}
	refreshToken := anyString(current["refreshToken"])
	if refreshToken == "" {
		refreshToken = anyString(creds["refreshToken"])
	}
	if refreshToken == "" {
		env.log().Debug().Msg("No refresh token is kept, so the sign-in can't be renewed")
		return "", credentials.Failed(anthropicconfig.Name, "missing_refresh_token", "No refresh token is kept for Claude Code.", true, nil)
	}
	if IsRotationConsumedUncommitted(refreshToken, credPath) {
		env.log().Debug().Msg("Refresh token was already used by an unsaved rotation, so it is not sent again. Sign in again.")
		return "", credentials.Failed(anthropicconfig.Name, "refresh_token_reused", "The Claude Code refresh token was already consumed.", true, nil)
	}
	fingerprint := refreshPrint(refreshToken)
	if refreshDead(refreshToken) {
		env.log().Debug().Msg("Claude Code's refresh token was already refused for good, so it is not sent again")
		return "", credentials.Failed(anthropicconfig.Name, "invalid_grant", "The Claude Code refresh token is no longer valid.", true, nil)
	}
	refreshed, err := refreshAnthropicOAuthPureFn(env, refreshToken, false)
	if err != nil {
		if IsTerminalAnthropicRefreshError(err) {
			spentRotationMu.Lock()
			deadRefreshTokenPrints[fingerprint] = true
			spentRotationMu.Unlock()
			env.log().Warn().Msgf("The Claude Code refresh token is no longer valid (%v), so icebath can't use that sign-in. Sign in to "+
				"Anthropic again.", err)
			code := "invalid_grant"
			var oe *AnthropicOAuthError
			if errors.As(err, &oe) && oe.Code != "" {
				code = oe.Code
			}
			return "", credentials.Failed(anthropicconfig.Name, code, err.Error(), true, err)
		}
		env.log().Debug().Msgf("Failed to refresh Claude Code token: %v", err)
		return "", err
	}
	ms, _ := anyFloat(refreshed["expires_at_ms"])
	if err := writeClaudeCodeCredentialsFn(env, anyString(refreshed["access_token"]), anyString(refreshed["refresh_token"]), int64(ms), nil, refreshToken); err != nil {
		env.log().Error().Msgf("Anthropic sign-in refresh rotated the token but couldn't save it to %s (%v), so the refresh failed. Sign "+
			"in again.", credPath, err)
		MarkRotationConsumedUncommitted(credPath, refreshToken, anyString(creds["accessToken"]), anyString(current["accessToken"]), anyString(current["refreshToken"]))
		return "", credentials.Failed(anthropicconfig.Name, "refresh_persist_failed", err.Error(), true, err)
	}
	env.log().Debug().Msg("Successfully refreshed Claude Code OAuth token")
	return anyString(refreshed["access_token"]), nil
}

// WriteClaudeCodeCredentials commits refreshed credentials to the Claude Code file and mirrors them into the Keychain
func WriteClaudeCodeCredentials(env PoolEnv, accessToken, refreshToken string, expiresAtMS int64, scopes []any, spentRefreshToken string) error {
	credPath := ClaudeCodeCredentialsPath(env)
	existing := map[string]any{}
	if raw, err := os.ReadFile(credPath); err == nil {
		if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &existing); err != nil {
			env.log().Error().Msgf("Failed to write refreshed credentials to %s: %v", credPath, err)
			return &CredentialPersistError{Path: credPath, Cause: err}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		env.log().Error().Msgf("Failed to write refreshed credentials to %s: %v", credPath, err)
		return &CredentialPersistError{Path: credPath, Cause: err}
	}
	oauth := map[string]any{"accessToken": accessToken, "refreshToken": refreshToken, "expiresAt": expiresAtMS}
	if scopes != nil {
		oauth["scopes"] = scopes
	} else if prev, ok := existing["claudeAiOauth"].(map[string]any); ok {
		if s, has := prev["scopes"]; has {
			oauth["scopes"] = s
		}
	}
	existing["claudeAiOauth"] = oauth
	err := commitPrivateJSON(env, credPath, existing, "credentials")
	claudeFiles.Forget(credPath)
	if err != nil {
		return err
	}
	mirrorClaudeCodeCredentialsToKeychain(env, accessToken, refreshToken, expiresAtMS, spentRefreshToken)
	return nil
}

// Rotates the token triple over the existing Keychain payload keeping its metadata
func mergeKeychainCredentialPayload(existing map[string]any, accessToken, refreshToken string, expiresAtMS int64) map[string]any {
	merged := cloneMap(existing)
	oauth := map[string]any{}
	if prev, ok := existing["claudeAiOauth"].(map[string]any); ok {
		oauth = cloneMap(prev)
	}
	oauth["accessToken"], oauth["refreshToken"], oauth["expiresAt"] = accessToken, refreshToken, expiresAtMS
	merged["claudeAiOauth"] = oauth
	return merged
}

// Writes the rotated pair into the Claude Code Keychain item that held the pair just spent
func mirrorClaudeCodeCredentialsToKeychain(env PoolEnv, accessToken, refreshToken string, expiresAtMS int64, spentRefreshToken string) {
	if runtime.GOOS != "darwin" {
		return
	}
	account, existing, ok := findClaudeCodeKeychainItem(env)
	if !ok {
		return
	}
	oauth, isMap := existing["claudeAiOauth"].(map[string]any)
	if !isMap || anyString(oauth["refreshToken"]) != spentRefreshToken {
		env.log().Debug().Msg("Keychain mirror skipped: item does not hold the pair that was just rotated")
		return
	}
	argv, line := keychainMirrorCommand(account, claudeCodeKeychainService(env), mergeKeychainCredentialPayload(existing, accessToken, refreshToken,
		expiresAtMS))
	_, stderr, code, err := runSecurity(argv[1:], line, 10*time.Second)
	forgetKeychainPayload(claudeCodeKeychainService(env))
	if err != nil {
		env.log().Debug().Msgf("Keychain mirror skipped (%v)", err)
		return
	}
	if code != 0 {
		env.log().Debug().Msgf("Keychain mirror failed (rc=%d): %s", code, strs.Head(strings.TrimSpace(stderr), 200))
	}
}

// Token of the Claude Code sign-in as its files keep it, read and never renewed here, so a look at it changes nothing Claude Code or another
// icebath shares: one run out is kept while its refresh token can renew it, which the renewal of the account does under the lock of the
// file once it is due. Empty when there is none, it ran out with no way to renew, or a rotation spent it and never saved what replaced it
func resolveClaudeCodeTokenFromCredentials(env PoolEnv, creds map[string]any) string {
	if creds == nil {
		creds = ReadClaudeCodeCredentials(env)
	}
	if creds == nil {
		return ""
	}
	if IsRotationConsumedUncommitted(anyString(creds["accessToken"]), ClaudeCodeCredentialsPath(env)) {
		env.log().Debug().Msg("Claude Code credentials hold a rotated but unsaved token, so they are refused")
		return ""
	}
	if refresh := anyString(creds["refreshToken"]); !IsClaudeCodeTokenValid(creds) && (refresh == "" || refreshDead(refresh)) {
		env.log().Debug().Msg("Claude Code credentials ran out and hold no refresh token that still works")
		return ""
	}
	return anyString(creds["accessToken"])
}

// Mark of a refresh token among those refused for good
func refreshPrint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])[:32]
}

// Whether the refresh token was refused for good, so it is never sent again
func refreshDead(token string) bool {
	spentRotationMu.Lock()
	defer spentRotationMu.Unlock()
	return deadRefreshTokenPrints[refreshPrint(token)]
}

// Whether the Claude Code sign-in ran out and keeps the refresh token that renews it
func claudeCodeDue(env PoolEnv) bool {
	creds := ReadClaudeCodeCredentials(env)
	return creds != nil && anyString(creds["refreshToken"]) != "" && !IsClaudeCodeTokenValid(creds)
}

// Prefers refreshable Claude Code credentials over a static env OAuth token
func preferRefreshableClaudeCodeToken(env PoolEnv, envToken string, creds map[string]any) string {
	if envToken == "" || !IsAnthropicOAuthToken(envToken) || creds == nil || anyString(creds["refreshToken"]) == "" {
		return ""
	}
	resolved := resolveClaudeCodeTokenFromCredentials(env, creds)
	if resolved != "" && resolved != envToken {
		env.log().Debug().Msg("Preferring Claude Code credential file over static env OAuth token so refresh can proceed")
		return resolved
	}
	return ""
}

// ResolveAnthropicToken resolves an Anthropic token from env and the borrowed Claude Code sign-in in order
func ResolveAnthropicToken(env PoolEnv) string {
	var cached map[string]any
	readOnce := false
	readCreds := func() map[string]any {
		if !readOnce {
			cached, readOnce = ReadClaudeCodeCredentials(env), true
		}
		return cached
	}
	firstEnv := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(env.secretStr(n)); v != "" {
				return v
			}
		}
		return ""
	}
	if token := firstEnv("ANTHROPIC_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"); token != "" {
		if preferred := preferRefreshableClaudeCodeToken(env, token, readCreds()); preferred != "" {
			token = preferred
		}
		return token
	}
	if apiKey := firstEnv("ANTHROPIC_API_KEY"); apiKey != "" {
		return apiKey
	}
	return resolveClaudeCodeTokenFromCredentials(env, readCreds())
}

// FileNotFoundError of a missing claude CLI so the setup flow guides a manual install
type claudeCLIMissingError struct{}

func (claudeCLIMissingError) Error() string {
	return "The claude program is not installed, so its setup token can't be made here. Install it with `npm install -g @anthropic-ai/claude-code`."
}

func (claudeCLIMissingError) Is(target error) bool { return target == fs.ErrNotExist }

// RunOAuthSetupToken runs claude setup-token interactively with the environment of the account's profile, or of the computer a sign-in
// runs on, the variables that place its sign-in among them, and returns the resulting token
func RunOAuthSetupToken(env PoolEnv) (string, error) {
	environ := env.environ()
	claudePath := findClaudeCodeCLI("claude", environ)
	if claudePath == "" {
		return "", claudeCLIMissingError{}
	}
	cmd := exec.CommandContext(env.ctx(), claudePath, "setup-token")
	cmd.Env = proc.Environ(environ)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, context.Canceled) {
			return "", nil
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return "", err
		}
	}
	return claudeSetupTokenResult(env), nil
}

// Token claude setup-token left behind, the Claude Code credentials then the token variables, empty when none holds one
func claudeSetupTokenResult(env PoolEnv) string {
	forgetClaudeCode(env)
	if creds := ReadClaudeCodeCredentials(env); creds != nil && IsClaudeCodeTokenValid(creds) {
		return anyString(creds["accessToken"])
	}
	for _, n := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_TOKEN"} {
		if v := strings.TrimSpace(env.secretStr(n)); v != "" {
			return v
		}
	}
	return ""
}

func generatePKCE() (string, string) {
	verifier := strs.Token(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// parseAnthropicCallback parses either a pasted callback URL (?code=...&state=... or ?code=...#state) or Claude's code#state copy format.
func parseAnthropicCallback(input string) (code, state, oauthErr, oauthErrDesc string) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", "", "", ""
	}
	if strings.Contains(trimmed, "://") || strings.Contains(trimmed, "?") || strings.HasPrefix(trimmed, "code=") || strings.HasPrefix(trimmed, "error=") {
		if parsed, err := url.Parse(trimmed); err == nil && (parsed.RawQuery != "" || parsed.Fragment != "") {
			q := parsed.Query()
			if e := strings.TrimSpace(q.Get("error")); e != "" {
				return "", strings.TrimSpace(q.Get("state")), e, strings.TrimSpace(q.Get("error_description"))
			}
			if c := strings.TrimSpace(q.Get("code")); c != "" {
				st := strings.TrimSpace(q.Get("state"))
				if st == "" && parsed.Fragment != "" {
					if fq, err := url.ParseQuery(parsed.Fragment); err == nil && strings.TrimSpace(fq.Get("state")) != "" {
						st = strings.TrimSpace(fq.Get("state"))
					} else {
						st = strings.TrimSpace(parsed.Fragment)
					}
				}
				return c, st, "", ""
			}
			if parsed.Fragment != "" {
				if fq, err := url.ParseQuery(parsed.Fragment); err == nil {
					if e := strings.TrimSpace(fq.Get("error")); e != "" {
						return "", strings.TrimSpace(fq.Get("state")), e, strings.TrimSpace(fq.Get("error_description"))
					}
					if c := strings.TrimSpace(fq.Get("code")); c != "" {
						return c, strings.TrimSpace(fq.Get("state")), "", ""
					}
				}
			}
		}
		if !strings.Contains(trimmed, "://") && !strings.Contains(trimmed, "?") {
			if q, err := url.ParseQuery(trimmed); err == nil {
				if e := strings.TrimSpace(q.Get("error")); e != "" {
					return "", strings.TrimSpace(q.Get("state")), e, strings.TrimSpace(q.Get("error_description"))
				}
				if c := strings.TrimSpace(q.Get("code")); c != "" {
					return c, strings.TrimSpace(q.Get("state")), "", ""
				}
			}
		}
	}
	c, st, _ := strings.Cut(trimmed, "#")
	return strings.TrimSpace(c), strings.TrimSpace(st), "", ""
}

// extractAnthropicIdentity extracts an account email, name, or org identifier from an OAuth token or profile payload.
func extractAnthropicIdentity(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	account, _ := payload["account"].(map[string]any)
	user, _ := payload["user"].(map[string]any)
	org, _ := payload["organization"].(map[string]any)
	return cmp.Or(
		credentials.Text(account["email_address"]),
		credentials.Text(account["email"]),
		credentials.Text(user["email_address"]),
		credentials.Text(user["email"]),
		credentials.Text(payload["email_address"]),
		credentials.Text(payload["email"]),
		credentials.Identity(credentials.Text(payload["id_token"])),
		credentials.Identity(credentials.Text(payload["access_token"])),
		credentials.Text(account["display_name"]),
		credentials.Text(user["name"]),
		credentials.Text(org["name"]),
		credentials.Text(account["uuid"]),
		credentials.Text(org["uuid"]),
	)
}

// anthropicOAuthIdentity resolves a human-readable identity for a Claude OAuth sign-in from the token response or, if absent, the OAuth profile endpoint.
func anthropicOAuthIdentity(env PoolEnv, result map[string]any, accessToken string) string {
	if id := extractAnthropicIdentity(result); id != "" {
		return id
	}
	if strings.TrimSpace(accessToken) == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(env.ctx(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/api/oauth/profile", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", "claude-code/2.1.0")
	resp, err := env.httpClient().Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	var profile map[string]any
	if json.Unmarshal(body, &profile) != nil {
		return ""
	}
	return extractAnthropicIdentity(profile)
}

// RunIcebathOAuthLoginTo runs the Claude Pro/Max PKCE sign in, printing its link and messages to out and opening a browser only when asked
func RunIcebathOAuthLoginTo(env PoolEnv, out io.Writer, prompt func(label string) (string, bool), show func(link string), openBrowser bool) map[string]any {
	state, _ := runIcebathOAuthLogin(env, out, prompt, show, nil, openBrowser)
	return state
}

func runIcebathOAuthLogin(env PoolEnv, out io.Writer, prompt func(label string) (string, bool), show func(link string), open func(link string) error, openBrowser bool) (map[string]any, error) {
	verifier, challenge := generatePKCE()
	oauthState := strs.Token(32)
	authURL := "https://claude.ai/oauth/authorize?" + encodeQuery([][2]string{
		{"code", "true"}, {"client_id", anthropicOAuthClientID}, {"response_type", "code"},
		{"redirect_uri", anthropicOAuthRedirectURI}, {"scope", anthropicOAuthScopes}, {"code_challenge", challenge},
		{"code_challenge_method", "S256"}, {"state", oauthState},
	})
	fmt.Fprintln(out, strings.Join([]string{"", "Sign in to Claude with your Claude Pro or Max plan.", "",
		"Open this address in your browser: " + authURL, ""}, "\n"))
	if show != nil {
		show(authURL)
	}
	if openBrowser && canOpenGraphicalBrowser(env) {
		opener := open
		if opener == nil {
			opener = func(target string) error { return browserutil.Open(context.Background(), target) }
		}
		if err := opener(authURL); err == nil {
			fmt.Fprintln(out, "The address is open in your browser.")
		} else {
			fmt.Fprintln(out, "Your browser could not be opened, so open the address yourself.")
		}
	}
	fmt.Fprint(out, "\nOnce you allow icebath, Claude shows a code (code#state) or redirects to a callback URL. Paste either the code#state or full callback URL here.\n\n")
	rawInput, ok := prompt("Code or callback URL: ")
	if !ok {
		if env.ctx().Err() != nil {
			return nil, errors.Join(credentials.ErrCancelled, env.ctx().Err())
		}
		return nil, credentials.ErrCancelled
	}
	rawInput = strings.TrimSpace(rawInput)
	if rawInput == "" {
		return nil, credentials.Failed(anthropicconfig.Name, "no_code", "No code was entered, so the sign-in stopped.", false, nil)
	}
	code, receivedState, oauthErr, oauthErrDesc := parseAnthropicCallback(rawInput)
	if oauthErr != "" {
		return nil, credentials.Failed(anthropicconfig.Name, "authorization_denied", "Claude refused the sign-in. It said: "+
			strings.TrimSuffix(strs.Filled(oauthErrDesc, oauthErr), ".")+".", false, nil)
	}
	if code == "" {
		return nil, credentials.Failed(anthropicconfig.Name, "no_code", "The pasted text did not include an authorization code. Paste the code#state or full callback URL and try again.", false, nil)
	}
	if receivedState == "" {
		return nil, credentials.Failed(anthropicconfig.Name, "state_mismatch", "The pasted text did not include the state value. Paste the complete code#state or full callback URL from Claude.", false, nil)
	}
	if subtle.ConstantTimeCompare([]byte(receivedState), []byte(oauthState)) != 1 {
		env.log().Warn().Msg("The OAuth state of the code does not match this sign-in, which may be a forged request, so it was refused")
		return nil, credentials.Failed(anthropicconfig.Name, "state_mismatch", "That code did not come from this sign-in, so it was refused. Start the sign-in again.", false, nil)
	}
	exchangeBody, err := json.Marshal(map[string]string{"grant_type": "authorization_code", "client_id": anthropicOAuthClientID,
		"code": code, "state": receivedState, "redirect_uri": anthropicOAuthRedirectURI, "code_verifier": verifier})
	if err != nil {
		return nil, credentials.Failed(anthropicconfig.Name, "token_exchange_failed", fmt.Sprintf("The code could not be sent to Claude: %v", err), false, err)
	}
	result, err := postAnthropicOAuthToken(env, exchangeBody, "application/json", 15*time.Second, "exchange", anthropicOAuthTokenUserAgent)
	if err != nil {
		var oe *AnthropicOAuthError
		if errors.As(err, &oe) {
			return nil, credentials.Failed(anthropicconfig.Name, cmp.Or(oe.Code, "token_exchange_error"), oe.Error(), oe.ReloginRequired(), err)
		}
		return nil, err
	}
	access := anyString(result["access_token"])
	if access == "" {
		return nil, credentials.Failed(anthropicconfig.Name, "token_exchange_no_access_token", "Claude finished the sign-in without sending a token. Start the sign-in again.", false, nil)
	}
	state := oauthTokenState(result, "")
	if id := anthropicOAuthIdentity(env, result, access); id != "" {
		state["identity"] = id
	}
	return state, nil
}

// Error wrapped by every failure to hand a URL to a browser
var errBrowserNotOpened = browserutil.ErrNoBrowser

// Opens an http or https URL with the first launcher that takes it, an error when none did
func openBrowserURL(target string) error { return browserutil.Open(context.Background(), target) }

// Opens an http or https URL in a browser for callers outside the package, the platform opener deciding between window and tab
func OpenBrowserTab(target string) error { return browserutil.Open(context.Background(), target) }

// PoolEnv is the dependency set the credential functions read and write through
type PoolEnv struct {
	// Fields of the account signed in with, and settings of its provider
	Account  config.View
	Provider config.View
	// Whether the provider may not take its credential from a variable or program, by name
	Ignores func(source string) bool
	Log     *zerolog.Logger
	// Client of the token requests, nil for one through the proxy of the environment
	HTTP *http.Client
	// Environment of the computer a sign-in runs on, as its front end gives it, read in place of the account's profile. nil outside a
	// sign-in
	Env httpx.Env
	// Call context of the token requests and the setup command
	Ctx context.Context
}

// Logger of the environment or the process default
func (env PoolEnv) log() *zerolog.Logger {
	if env.Log != nil {
		return env.Log
	}
	return &log.Logger
}

func (env PoolEnv) ctx() context.Context {
	if env.Ctx != nil {
		return env.Ctx
	}
	return context.Background()
}

// Variable of the environment: of the computer a sign-in runs on, an empty one standing for unset, otherwise of the account's profile
func (env PoolEnv) lookup(name string) (string, bool) {
	if env.Env != nil {
		value := env.Env(name)
		return value, value != ""
	}
	return env.Account.LookupEnv(name)
}

// Variable of the environment, empty when unset
func (env PoolEnv) getenv(name string) string {
	value, _ := env.lookup(name)
	return value
}

// Variables a sign-in hands the claude program beside those of the machine, as the computer it runs on has them: where Claude Code
// keeps its sign-in, the proxy and the authorities it trusts
var claudeVariables = []string{claudeConfigEnv, claudeSecureStorageEnv, "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY",
	"all_proxy", "NO_PROXY", "no_proxy", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// Environment the claude program runs with: the account's profile's, otherwise, in a sign-in, the machine's own variables, its terminal and
// desktop that a browser opens on, and what the computer the sign-in runs on sets of claudeVariables
func (env PoolEnv) environ() map[string]string {
	if env.Env == nil {
		return env.Account.Environ()
	}
	out := proc.Machine("TERM", "COLORTERM", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")
	for _, name := range claudeVariables {
		if value := env.Env(name); value != "" {
			out[name] = value
		}
	}
	return out
}

// secretStr returns a credential variable's value: the matching account field when it is set, otherwise the environment variable unless
// the pool ignores that variable
func (env PoolEnv) secretStr(name string) string {
	field, bound := map[string]string{
		anthropicconfig.APIKeyEnv:     anthropicconfig.APIKey,
		anthropicconfig.TokenEnv:      anthropicconfig.Token,
		anthropicconfig.OAuthTokenEnv: anthropicconfig.OAuthToken,
	}[name]
	if value := env.Account.GetString(field); bound && value != "" {
		return value
	}
	if env.Ignores != nil && env.Ignores(name) {
		return ""
	}
	return env.getenv(name)
}

// fileLock takes the cross process advisory lock for an auth path and returns its releaser
func (env PoolEnv) fileLock(authPath string, timeout time.Duration) (func(), error) {
	lockPath := strings.TrimSuffix(authPath, filepath.Ext(authPath)) + ".lock"
	if timeout < time.Second {
		timeout = time.Second
	}
	return fsx.Lock(env.ctx(), lockPath, timeout)
}

// Longest wait for the cross process lock of an auth path
const AuthLockTimeout = 15 * time.Second

// OAuth error codes after which replaying the same refresh token can never succeed
var oauthGrantDeadCodes = map[string]bool{"invalid_grant": true, "invalid_token": true, "refresh_token_reused": true, "unauthorized_client": true}

var nowFunc = time.Now

func anyString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	}
	return stringifyAny(v)
}

func anyFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// FingerprintSecretValue returns sha256 prefixed sixteen hex digest of a secret or empty for blank input
func FingerprintSecretValue(value any) string {
	text := stringifyAny(value)
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

// stringifyAny renders a JSON scalar the way Python str does for fingerprinting
func stringifyAny(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// Query string of the pairs in their order, each name and value escaped
func encodeQuery(pairs [][2]string) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p[0]))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p[1]))
	}
	return b.String()
}

// Float value of a variable of the account's environment, an infinity for one too large, def when unset, blank or not a number
func (env PoolEnv) envFloat(name string, def float64) float64 {
	value := env.getenv(name)
	raw := strings.TrimSpace(value)
	if raw == "" {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return def
	}
	return f
}

// Install prefixes probed in addition to PATH for the Claude Code CLI
var anthClaudeCodePrefixes = []string{
	"~/.local/bin", "~/.claude/local", "~/bin", "~/.npm-global/bin", "~/.bun/bin",
	"~/.volta/bin", "/opt/homebrew/bin", "/usr/local/bin",
}

var anthClaudeCodeNames = []string{"claude", "claude-code"}

// Path of a bare Claude Code command on the search path of the environment it runs with, otherwise in an install prefix, empty for any
// other command
func findClaudeCodeCLI(command string, environ map[string]string) string {
	if !slices.Contains(anthClaudeCodeNames, command) {
		return ""
	}
	if hit := packages.Lookup(command, environ); hit != command {
		return hit
	}
	for _, prefix := range anthClaudeCodePrefixes {
		p := filepath.Join(fsx.ExpandHome(prefix), command)
		if fsx.IsFile(p) {
			return p
		}
	}
	return ""
}

// Console browsers the system opener would launch inside the terminal, hijacking the TTY
var consoleBrowserNames = map[string]bool{
	"w3m": true, "lynx": true, "links": true, "links2": true, "elinks": true, "www-browser": true, "browsh": true,
	"carbonyl": true,
}

// Whether a launcher's program is a console browser, its directory and any .exe suffix ignored
func namesConsoleBrowser(program string) bool {
	return consoleBrowserNames[strings.TrimSuffix(strings.ToLower(filepath.Base(program)), ".exe")]
}

// True only when not remote/contained/headless and the first launcher a browser open tries is a graphical one rather than a console browser taking the terminal
func canOpenGraphicalBrowser(env PoolEnv) bool {
	if credentials.Remote() || install.Contained() {
		return false
	}
	getenv := func(name string) string {
		if env.Env != nil {
			return env.Env(name)
		}
		if v, ok := env.Account.LookupEnv(name); ok {
			return v
		}
		return os.Getenv(name)
	}
	if runtime.GOOS == "linux" && getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == "" && getenv("MIR_SOCKET") == "" {
		return false
	}
	if getenv("BROWSER") == "www-browser" {
		return false
	}
	launchers := browserutil.Launchers()
	if len(launchers) == 0 {
		return false
	}
	first := launchers[0]
	return !first.Terminal && (len(first.Args) == 0 || !namesConsoleBrowser(first.Args[0]))
}
