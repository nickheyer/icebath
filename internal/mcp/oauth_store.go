package mcp

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// JSON key storing the token's issuing authorization server.
const issuerKey = "icebath_issuer"

// Store persists OAuth tokens, client registration, server metadata, and CIMD rejection state on disk.
type Store struct {
	dir  string
	name string

	mu sync.Mutex
	// Issuer loaded from disk and issuer bound to subsequent writes.
	loaded, bound string
}

func NewStore(dir, server string) *Store {
	return &Store{dir: dir, name: server}
}

func (s *Store) Server() string { return s.name }

// fileName sanitizes a server name into a filesystem-safe stem capped at 60 runes.
func fileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return cmp.Or(strs.Head(strings.Trim(b.String(), "_"), 60), "default")
}

func (s *Store) path(suffix string) string { return filepath.Join(s.dir, fileName(s.name)+suffix) }

func (s *Store) TokensPath() string { return s.path(".json") }

func (s *Store) clientPath() string { return s.path(".client.json") }

func (s *Store) metaPath() string { return s.path(".meta.json") }

func (s *Store) cimdPath() string { return s.path(".cimd-off") }

// readObject reads and decodes a JSON object file, returning nil if missing or invalid.
func readObject(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", path).Err(err).Msg("Failed to read MCP OAuth state")
		}
		return nil
	}
	value, err := DecodeExact(data)
	object, ok := value.(map[string]any)
	if err != nil || !ok {
		log.Warn().Str("path", path).Msg("Corrupt MCP OAuth state, ignoring")
		return nil
	}
	return object
}

// writeObject writes value as owner-only JSON (0600) inside an owner-only directory (0700).
func writeObject(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	os.Chmod(filepath.Dir(path), 0o700)
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// Tokens loads stored OAuth tokens and computes expiry, or nil if unavailable.
func (s *Store) Tokens() *Token {
	m := readObject(s.TokensPath())
	issuer, _ := m[issuerKey].(string)
	s.mu.Lock()
	s.loaded = issuer
	s.mu.Unlock()
	if m == nil {
		return nil
	}
	t, err := parseToken(m)
	if err != nil {
		log.Warn().Str("server", s.name).Err(err).Msg("Corrupt MCP OAuth tokens, ignoring")
		return nil
	}
	if at, ok := number(m["expires_at"]); ok {
		t.Expiry = time.Unix(0, int64(at*1e9))
	} else if t.ExpiresIn > 0 {
		if info, err := os.Stat(s.TokensPath()); err == nil {
			t.Expiry = info.ModTime().Add(time.Duration(t.ExpiresIn) * time.Second)
		}
	}
	return t
}

// SetTokens saves tokens with their absolute expiry and bound issuer.
func (s *Store) SetTokens(t *Token) error {
	payload := t.object()
	if !t.Expiry.IsZero() {
		payload["expires_at"] = float64(t.Expiry.UnixNano()) / 1e9
	}
	s.mu.Lock()
	if s.bound != "" {
		payload[issuerKey] = s.bound
		s.loaded = s.bound
	}
	s.mu.Unlock()
	return writeObject(s.TokensPath(), payload)
}

// LoadedIssuer returns the issuer recorded on the loaded token file.
func (s *Store) LoadedIssuer() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loaded
}

// Bind sets the issuer recorded on subsequent SetTokens writes.
func (s *Store) Bind(issuer string) {
	s.mu.Lock()
	s.bound = issuer
	s.mu.Unlock()
}

// StampIssuer writes issuer to token files that do not yet record one.
func (s *Store) StampIssuer(issuer string) {
	m := readObject(s.TokensPath())
	if m == nil || m[issuerKey] != nil {
		return
	}
	m[issuerKey] = issuer
	if err := writeObject(s.TokensPath(), m); err == nil {
		s.mu.Lock()
		s.loaded = issuer
		s.mu.Unlock()
	}
}

// StripRefresh removes refresh_token from the stored token file.
func (s *Store) StripRefresh() {
	m := readObject(s.TokensPath())
	if m == nil {
		return
	}
	delete(m, "refresh_token")
	writeObject(s.TokensPath(), m)
}

// Client loads the stored client registration, or nil if unavailable.
func (s *Store) Client() *ClientInfo {
	m := readObject(s.clientPath())
	if m == nil {
		return nil
	}
	info, err := parseClientInfo(m)
	if err != nil {
		log.Warn().Str("server", s.name).Err(err).Msg("Corrupt MCP OAuth client registration, ignoring")
		return nil
	}
	return info
}

func (s *Store) SetClient(info *ClientInfo) error {
	return writeObject(s.clientPath(), info.object())
}

// DropClient removes the stored client registration and reports whether it existed.
func (s *Store) DropClient() bool {
	return os.Remove(s.clientPath()) == nil
}

// Metadata loads stored authorization server metadata, or nil if unavailable.
func (s *Store) Metadata() *ServerMetadata {
	m := readObject(s.metaPath())
	if m == nil {
		return nil
	}
	md, err := parseServerMetadata(m, true)
	if err != nil {
		return nil
	}
	return md
}

func (s *Store) SetMetadata(md *ServerMetadata) error {
	return writeObject(s.metaPath(), md.raw)
}

// MarkCIMDRejected records that the authorization server rejected CIMD.
func (s *Store) MarkCIMDRejected() {
	fsx.Write(s.cimdPath(), nil, 0o600)
}

func (s *Store) CIMDRejected() bool {
	return fsx.Exists(s.cimdPath())
}

// HasTokens reports whether a token file exists.
func (s *Store) HasTokens() bool {
	return fsx.Exists(s.TokensPath())
}

// Move renames all OAuth state files for a server, failing if the target server already has state.
func (s *Store) Move(to string) error {
	next := NewStore(s.dir, to)
	pairs := [][2]string{{s.TokensPath(), next.TokensPath()}, {s.clientPath(), next.clientPath()}, {s.metaPath(), next.metaPath()},
		{s.cimdPath(), next.cimdPath()}}
	for _, pair := range pairs {
		if pair[0] == pair[1] {
			return nil
		}
		if _, err := os.Stat(pair[1]); err == nil {
			return errors.New("MCP server " + to + " already has OAuth state, so " + s.name + " was not renamed.")
		}
	}
	var errs []error
	for _, pair := range pairs {
		if err := os.Rename(pair[0], pair[1]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	s.mu.Lock()
	s.name = to
	s.mu.Unlock()
	return errors.Join(errs...)
}

// Remove deletes stored tokens, registration, and CIMD state (and metadata unless keepMetadata is true).
func (s *Store) Remove(keepMetadata bool) error {
	paths := []string{s.TokensPath(), s.clientPath(), s.cimdPath()}
	if !keepMetadata {
		paths = append(paths, s.metaPath())
	}
	var errs []error
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Stamp captures file versions and fsx.Settled status for token and client files to detect external writes.
type Stamp struct {
	versions [2]string
	settled  bool
}

func (s *Store) Stamp() Stamp {
	stamp := Stamp{settled: true}
	for i, path := range []string{s.TokensPath(), s.clientPath()} {
		version, settled := fsx.Settled(path)
		stamp.versions[i], stamp.settled = version, stamp.settled && settled
	}
	return stamp
}

// Holds reports whether both files were settled and unchanged since the Stamp was taken.
func (s Stamp) Holds(now Stamp) bool {
	return s.settled && s.versions == now.versions
}

// Snapshot reads all state files into memory for rollback.
func (s *Store) Snapshot() map[string][]byte {
	snap := map[string][]byte{}
	for _, path := range []string{s.TokensPath(), s.clientPath(), s.metaPath(), s.cimdPath()} {
		if data, err := os.ReadFile(path); err == nil {
			snap[path] = data
		}
	}
	return snap
}

// Restore writes state files back from snap and deletes any files absent from snap.
func (s *Store) Restore(snap map[string][]byte) error {
	var errs []error
	for _, path := range []string{s.TokensPath(), s.clientPath(), s.metaPath(), s.cimdPath()} {
		data, kept := snap[path]
		if !kept {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		errs = append(errs, fsx.Write(path, data, 0o600))
	}
	return errors.Join(errs...)
}
