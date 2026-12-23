package secrets

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardenpackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Timeout for secret list invocations.
	runTimeout = 30 * time.Second
	// Timeout for project list invocations.
	projectsTimeout = 15 * time.Second
	cacheName       = "bws_cache.json"
	encryptedName   = "bws_cache.enc.json"
	encryptedFormat = 1
	encryptedInfo   = "icebath-bws-encrypted-cache-v1"
)

// Error classification rules for bws failures, evaluated in order.
var rules = []secrets.Rule{
	{Kind: secrets.Timeout, Words: []string{"timed out", "did not answer within"}},
	{Kind: secrets.BinaryMissing, Words: []string{"bws is not installed", "can't start"}},
	{Kind: secrets.AuthFailed, Words: []string{"unauthorized", "invalid token", "access token", "401", "403", "invalid_client", "invalid_grant", "400 bad request"}},
	{Kind: secrets.Network, Words: []string{"network", "connection", "resolve", "download", "dns"}},
}

// ManualDownload is where bws can be downloaded by hand when icebath cannot install it.
const ManualDownload = "https://github.com/bitwarden/sdk-sm/releases"

// Bws wraps the bws program of Bitwarden Secrets Manager and the encrypted and plain secret caches.
type Bws struct {
	packages *packages.Registry
	cache    *secrets.Cache
}

// Find locates bws on PATH or in the package store, optionally installing it when allowed.
func (b *Bws) Find(ctx context.Context, cfg *config.Config, install bool) string {
	return b.packages.Host().Program(ctx, cfg, bitwardenpackages.Bws, "bws", install)
}

// Install installs or repairs the pinned bws binary and returns its path.
func (b *Bws) Install(ctx context.Context, cfg *config.Config) (string, error) {
	return b.packages.Host().Provide(ctx, cfg, bitwardenpackages.Bws)
}

// Version returns the installed bws version, or "version unknown".
func (b *Bws) Version(ctx context.Context, binary string) string {
	return secrets.Version(ctx, binary, nil)
}

// accessTokenEnv is the variable bws reads the access token from.
const accessTokenEnv = "BWS_ACCESS_TOKEN"

// child constructs the environment for a bws invocation with token, server URL, and NO_COLOR set. An empty server leaves the
// ServerURLEnv of env in place, which bws uses, else the US cloud.
func child(env map[string]string, token, server string) map[string]string {
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	out[accessTokenEnv] = token
	if _, set := out["NO_COLOR"]; !set {
		out["NO_COLOR"] = "1"
	}
	if server != "" {
		out[bitwardenconfig.ServerURLEnv] = server
	}
	return out
}

// Pull configures a secret fetch from a Bitwarden Secrets Manager project.
type Pull struct {
	Token, Project, Server string
	// Path to bws binary, discovered and installed if empty.
	Binary string
	// Profile directory where cache files are stored.
	Dir string
	// Cache TTL and whether caching is enabled.
	TTL   time.Duration
	Cache bool
	// Store an AES-GCM encrypted cache used only on network/timeout failures up to MaxStale.
	Encrypted bool
	MaxStale  time.Duration
	// Base environment passed to bws.
	Env map[string]string
}

// key returns the cache key scoped by token fingerprint, project ID, and server URL.
func (p Pull) key() string {
	return strings.Join([]string{secrets.Fingerprint(p.Token), p.Project, p.Server}, "|")
}

// Pull returns project secrets from cache when fresh, or fetches them via bws with stale-cache fallback on network/timeout errors.
func (b *Bws) Pull(ctx context.Context, cfg *config.Config, p Pull) (map[string]string, []string, error) {
	if p.Token == "" {
		return nil, nil, errors.New("No Bitwarden access token is set. Set up Bitwarden from your icebath client to add one.")
	}
	if p.Project == "" {
		return nil, nil, errors.New("No Bitwarden project is selected. Set up Bitwarden from your icebath client to choose one.")
	}
	key := p.key()
	encrypted := func(age time.Duration) (secrets.Entry, bool) { return b.readEncrypted(p.Dir, key, p.Token, age) }
	if p.Cache && p.TTL > 0 {
		var read func() (secrets.Entry, bool)
		if p.Encrypted {
			read = func() (secrets.Entry, bool) { return encrypted(p.TTL) }
		}
		cached, ok, err := b.cache.Lookup(p.Dir, key, p.TTL, read)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			return cached.Secrets, nil, nil
		}
	}
	binary := p.Binary
	if binary == "" {
		binary = b.Find(ctx, cfg, true)
	}
	if binary == "" {
		return nil, nil, errors.New("bws is not installed and could not be downloaded. Install it with /programs install bws, or download it from " +
			ManualDownload + ".")
	}
	got, warnings, err := b.list(ctx, binary, p)
	if err != nil {
		kind := secrets.Classify(err.Error(), rules)
		if p.Cache && (kind == secrets.Network || kind == secrets.Timeout) {
			var stale secrets.Entry
			found, label := false, ""
			if p.Encrypted {
				stale, found = encrypted(p.MaxStale)
				label = "the encrypted offline cache"
			} else if p.TTL > 0 {
				var readErr error
				if stale, found, readErr = b.cache.Read(p.Dir, key, time.Duration(1<<62)); readErr != nil {
					return nil, nil, readErr
				}
				label = "the local cache"
			}
			if found {
				b.cache.Remember(key, stale)
				return stale.Secrets, []string{fmt.Sprintf("Bitwarden is unreachable, using %s from %s ago. %s", label,
					strs.Rounded(time.Since(stale.Fetched)), strs.Sentence(err.Error()))}, nil
			}
		}
		return nil, nil, err
	}
	entry := secrets.Entry{Secrets: got, Fetched: time.Now()}
	if p.Cache {
		if p.TTL > 0 {
			b.cache.Remember(key, entry)
		}
		if p.Encrypted {
			b.writeEncrypted(p.Dir, key, p.Token, entry)
		} else {
			b.cache.Write(p.Dir, key, entry, p.TTL)
		}
	}
	return got, warnings, nil
}

// Matches numbered cause lines in bws error output, compiled on first use.
var causeNumber = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d+:\s*`) })

// summarize extracts numbered error causes from bws stderr, falling back to trimmed output.
func summarize(raw string) string {
	text := strings.TrimSpace(strings.ReplaceAll(raw, "\x1b", ""))
	var causes []string
	numbered := causeNumber()
	for line := range strings.Lines(text) {
		stripped := strings.TrimSpace(line)
		if strings.HasPrefix(stripped, "Location:") || strings.HasPrefix(stripped, "Backtrace omitted") || strings.HasPrefix(stripped, "Run with ") {
			break
		}
		if stripped == "" || stripped == "Error:" {
			continue
		}
		if cause := numbered.ReplaceAllString(stripped, ""); cause != "" {
			causes = append(causes, cause)
		}
	}
	if len(causes) > 0 {
		return strings.Join(causes, "; ")
	}
	return text
}

// list invokes bws to fetch all project secrets with keys that are valid environment variable names.
func (b *Bws) list(ctx context.Context, binary string, p Pull) (map[string]string, []string, error) {
	out, err := secrets.Run(ctx, []string{binary, "secret", "list", p.Project, "--output", "json"}, child(p.Env, p.Token, p.Server), runTimeout, "bws",
		fmt.Sprintf("bws timed out after %s while loading secrets.", strs.Span(runTimeout)), nil)
	if err != nil {
		return nil, nil, err
	}
	if out.Code != 0 {
		text := out.Stderr
		if text == "" {
			text = out.Stdout
		}
		return nil, nil, fmt.Errorf("bws exited with code %d: %s", out.Code, strs.Sentence(summarize(text)))
	}
	raw := strings.TrimSpace(out.Stdout)
	if raw == "" {
		return map[string]string{}, []string{"bws returned empty output. The project may contain no secrets."}, nil
	}
	var payload any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, nil, fmt.Errorf("failed to parse bws secret output: %w", err)
	}
	items, ok := payload.([]any)
	if !ok {
		return nil, nil, errors.New("bws returned unexpected JSON instead of a secret list.")
	}
	found := map[string]string{}
	var warnings []string
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		key, keyOK := m["key"].(string)
		value, valueOK := m["value"].(string)
		if !keyOK || !valueOK {
			continue
		}
		if config.EnvName(key) {
			found[key] = value
		} else {
			warnings = append(warnings, fmt.Sprintf("Skipped secret %q because its name is not a valid environment variable.", key))
		}
	}
	return found, warnings, nil
}

// Project represents a Bitwarden Secrets Manager project.
type Project struct {
	ID, Name string
}

// Refusal describes a failed project listing and its classified cause ("region" or "token").
type Refusal struct {
	Text, Cause string
}

// Error substrings mapped to project-listing failure causes, evaluated in order.
var causes = []struct {
	words []string
	cause string
}{
	{[]string{"invalid_client", "400 bad request"}, "region"},
	{[]string{"authorization", "invalid"}, "token"},
}

func cause(text string) string {
	lowered := strings.ToLower(text)
	for _, entry := range causes {
		for _, word := range entry.words {
			if strings.Contains(lowered, word) {
				return entry.cause
			}
		}
	}
	return ""
}

// Projects lists all Bitwarden projects accessible to the given token.
func (b *Bws) Projects(ctx context.Context, binary, token, server string, env map[string]string) ([]Project, *Refusal) {
	out, err := secrets.Run(ctx, []string{binary, "project", "list", "--output", "json"}, child(env, token, server), projectsTimeout, "bws",
		fmt.Sprintf("bws timed out after %s while listing projects.", strs.Span(projectsTimeout)), nil)
	if err != nil {
		return nil, &Refusal{Text: err.Error()}
	}
	if out.Code != 0 {
		text := strings.TrimSpace(out.Stderr)
		if text == "" {
			text = strings.TrimSpace(out.Stdout)
		}
		return nil, &Refusal{Text: "Bitwarden failed to list projects: " + strs.Sentence(text), Cause: cause(text)}
	}
	raw := strings.TrimSpace(out.Stdout)
	if raw == "" {
		raw = "[]"
	}
	var items []any
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		var other any
		if json.Unmarshal([]byte(raw), &other) == nil {
			return []Project{}, nil
		}
		return nil, &Refusal{Text: "Failed to parse bws project list: " + strs.Sentence(err.Error())}
	}
	projects := []Project{}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := field(m, "id")
		if id == "" || id == "?" {
			continue
		}
		projects = append(projects, Project{ID: id, Name: field(m, "name")})
	}
	return projects, nil
}

// field formats map[key] as a string, returning "?" if missing or nil.
func field(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return "?"
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// encryptionKey derives the 32-byte AES-256 key for the encrypted cache using HKDF-SHA256.
func encryptionKey(token string, salt []byte) []byte {
	key, err := hkdf.Key(sha256.New, []byte(token), salt, encryptedInfo, 32)
	if err != nil {
		panic("bitwarden: hkdf refused a 32 byte key: " + err.Error())
	}
	return key
}

// writeEncrypted stores an AES-GCM encrypted cache entry and removes any plaintext cache file.
func (b *Bws) writeEncrypted(dir, key, token string, entry secrets.Entry) {
	salt, nonce := make([]byte, 16), make([]byte, 12)
	rand.Read(salt)
	rand.Read(nonce)
	plain, err := json.Marshal(secrets.Encode(entry))
	if err != nil {
		return
	}
	block, err := aes.NewCipher(encryptionKey(token, salt))
	if err != nil {
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return
	}
	sealed := gcm.Seal(nil, nonce, plain, []byte(key))
	payload := map[string]any{"version": encryptedFormat, "key": key, "salt": base64.StdEncoding.EncodeToString(salt),
		"nonce": base64.StdEncoding.EncodeToString(nonce), "ciphertext": base64.StdEncoding.EncodeToString(sealed)}
	if secrets.WriteJSON(b.encryptedPath(dir), payload) == nil {
		secrets.RemoveFile(b.cache.Path(dir))
	}
}

func (b *Bws) encryptedPath(dir string) string {
	return (&secrets.Cache{Name: encryptedName}).Path(dir)
}

// readEncrypted loads and decrypts the offline cache if valid for key, token, and maximum age.
func (b *Bws) readEncrypted(dir, key, token string, age time.Duration) (secrets.Entry, bool) {
	if age <= 0 {
		return secrets.Entry{}, false
	}
	data, err := os.ReadFile(b.encryptedPath(dir))
	if err != nil {
		return secrets.Entry{}, false
	}
	var payload map[string]any
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &payload) != nil {
		return secrets.Entry{}, false
	}
	if version, _ := payload["version"].(float64); int(version) != encryptedFormat {
		return secrets.Entry{}, false
	}
	if stored, _ := payload["key"].(string); stored != key {
		return secrets.Entry{}, false
	}
	decode := func(name string) ([]byte, bool) {
		text, _ := payload[name].(string)
		out, err := base64.StdEncoding.Strict().DecodeString(text)
		return out, err == nil
	}
	salt, okSalt := decode("salt")
	nonce, okNonce := decode("nonce")
	sealed, okSealed := decode("ciphertext")
	if !okSalt || !okNonce || !okSealed {
		return secrets.Entry{}, false
	}
	block, err := aes.NewCipher(encryptionKey(token, salt))
	if err != nil {
		return secrets.Entry{}, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return secrets.Entry{}, false
	}
	plain, err := gcm.Open(nil, nonce, sealed, []byte(key))
	if err != nil {
		return secrets.Entry{}, false
	}
	var decoded map[string]any
	if json.Unmarshal(plain, &decoded) != nil {
		return secrets.Entry{}, false
	}
	entry, ok := secrets.Decode(decoded)
	if !ok {
		return secrets.Entry{}, false
	}
	if since := time.Since(entry.Fetched); since < 0 || since > age {
		return secrets.Entry{}, false
	}
	return entry, true
}

// Clear removes both in-memory and on-disk caches (plaintext and encrypted) after a token change.
func (b *Bws) Clear(dir string) {
	b.cache.Clear(dir)
	secrets.RemoveFile(b.encryptedPath(dir))
}
