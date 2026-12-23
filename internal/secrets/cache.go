package secrets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Fingerprint returns a 16-hex-character SHA-256 prefix for keying a secret cache.
func Fingerprint(material string) string {
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])[:16]
}

// Entry stores cached secrets and the timestamp when they were fetched.
type Entry struct {
	Secrets map[string]string
	Fetched time.Time
}

// Fresh reports whether the entry is within ttl.
func (e Entry) Fresh(ttl time.Duration) bool {
	return ttl > 0 && time.Since(e.Fetched) < ttl
}

// Decode parses a cache entry from a JSON map containing "secrets" and "fetched_at", keeping string values only.
func Decode(payload map[string]any) (Entry, bool) {
	raw, ok := payload["secrets"].(map[string]any)
	if !ok {
		return Entry{}, false
	}
	at, ok := payload["fetched_at"].(float64)
	if !ok || math.IsNaN(at) || math.IsInf(at, 0) {
		return Entry{}, false
	}
	secrets := map[string]string{}
	for name, value := range raw {
		if text, ok := value.(string); ok {
			secrets[name] = text
		}
	}
	whole, fraction := math.Modf(at)
	return Entry{Secrets: secrets, Fetched: time.Unix(int64(whole), int64(fraction*1e9))}, true
}

// Encode serializes a cache entry into a JSON map with "secrets" and Unix-second "fetched_at".
func Encode(entry Entry) map[string]any {
	return map[string]any{"secrets": entry.Secrets, "fetched_at": float64(entry.Fetched.UnixNano()) / 1e9}
}

// WriteJSON atomically writes payload as JSON with mode 0600 inside a 0700 directory.
func WriteJSON(path string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return fsx.Write(path, data, 0o600)
}

// Cache stores fetched secrets in memory and on disk within the profile directory.
type Cache struct {
	// Name is the cache filename inside the profile directory.
	Name   string
	mu     sync.Mutex
	memory map[string]Entry
}

// Path returns the full cache file path inside dir.
func (c *Cache) Path(dir string) string {
	return filepath.Join(dir, c.Name)
}

// Read loads a fresh entry for key from disk, returning an error only if the file is not valid UTF-8.
func (c *Cache) Read(dir, key string, ttl time.Duration) (Entry, bool, error) {
	if ttl <= 0 {
		return Entry{}, false, nil
	}
	path := c.Path(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, false, nil
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return Entry{}, false, fmt.Errorf("Cannot read the secret cache in %s because it is not valid UTF-8 text. Delete the file to re-fetch from the store.", path)
	}
	var payload map[string]any
	if json.Unmarshal(data, &payload) != nil {
		return Entry{}, false, nil
	}
	if stored, ok := payload["key"].(string); !ok || stored != key {
		return Entry{}, false, nil
	}
	entry, ok := Decode(payload)
	if !ok || !entry.Fresh(ttl) {
		return Entry{}, false, nil
	}
	return entry, true, nil
}

// Write persists entry to disk when ttl is positive.
func (c *Cache) Write(dir, key string, entry Entry, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	payload := Encode(entry)
	payload["key"] = key
	_ = WriteJSON(c.Path(dir), payload)
}

// Lookup returns a fresh entry from memory, disk, or the optional read callback, caching any result in memory.
func (c *Cache) Lookup(dir, key string, ttl time.Duration, read func() (Entry, bool)) (Entry, bool, error) {
	c.mu.Lock()
	held, ok := c.memory[key]
	c.mu.Unlock()
	if ok && held.Fresh(ttl) {
		return Entry{Secrets: maps.Clone(held.Secrets), Fetched: held.Fetched}, true, nil
	}
	var entry Entry
	var found bool
	if read != nil {
		entry, found = read()
	} else {
		var err error
		if entry, found, err = c.Read(dir, key, ttl); err != nil {
			return Entry{}, false, err
		}
	}
	if found {
		c.Remember(key, entry)
		entry = Entry{Secrets: maps.Clone(entry.Secrets), Fetched: entry.Fetched}
	}
	return entry, found, nil
}

// Remember caches entry in memory for key.
func (c *Cache) Remember(key string, entry Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.memory == nil {
		c.memory = map[string]Entry{}
	}
	c.memory[key] = Entry{Secrets: maps.Clone(entry.Secrets), Fetched: entry.Fetched}
}

// Store saves entry in memory and on disk.
func (c *Cache) Store(dir, key string, entry Entry, ttl time.Duration) {
	c.Remember(key, entry)
	c.Write(dir, key, entry, ttl)
}

// Clear removes all cached entries from memory and deletes the cache file.
func (c *Cache) Clear(dir string) {
	c.mu.Lock()
	clear(c.memory)
	c.mu.Unlock()
	RemoveFile(c.Path(dir))
}

// RemoveFile deletes path if it exists and is not a directory.
func RemoveFile(path string) {
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		_ = os.Remove(path)
	}
}
