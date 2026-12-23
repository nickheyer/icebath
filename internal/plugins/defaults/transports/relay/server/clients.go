package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Client represents an authorized external application with its hashed key, allowed providers, rate limit, and usage.
type Client struct {
	Name string    `json:"name"`
	Hash string    `json:"hash"`
	Made time.Time `json:"made"`
	// Allowed provider IDs; empty allows all relay providers.
	Providers []string `json:"providers,omitempty"`
	// Per-minute request limit; 0 means unlimited.
	Limit int  `json:"limit,omitempty"`
	Used  Used `json:"used"`
}

// Used tracks cumulative request and token usage for a client.
type Used struct {
	Requests, Refused                   int64
	Input, Output, CacheRead, Reasoning int64
	// Estimated cost in USD based on known model pricing.
	Cost float64
	Last time.Time
}

// clientsPath returns the path to the profile's clients JSON file.
func clientsPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), relayconfig.Folder, relayconfig.ClientsName)
}

// ClientsPath returns the path to the profile's relay clients file.
func ClientsPath(cfg *config.Config) string {
	return clientsPath(cfg)
}

// hashOf returns the hex-encoded SHA-256 digest of key.
func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// newKey generates a new prefixed random relay client API key.
func newKey() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return relayconfig.KeyPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// Clients returns all configured clients for cfg's profile.
func (r *Relay) Clients(cfg *config.Config) ([]Client, error) {
	r.kept.Lock()
	defer r.kept.Unlock()
	return readClients(cfg)
}

func readClients(cfg *config.Config) ([]Client, error) {
	data, err := os.ReadFile(clientsPath(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var clients []Client
	if err := json.Unmarshal(data, &clients); err != nil {
		return nil, fmt.Errorf("Failed to read relay clients from %s: %v. Remove the file to reset.", clientsPath(cfg), err)
	}
	return clients, nil
}

// writeClients persists clients to disk with 0600 permissions.
func writeClients(cfg *config.Config, clients []Client) error {
	data, err := json.MarshalIndent(clients, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(clientsPath(cfg), data, 0o600)
}

// change atomically reads, transforms, and writes the profile's clients list.
func (r *Relay) change(cfg *config.Config, edit func(clients []Client) ([]Client, error)) error {
	r.kept.Lock()
	defer r.kept.Unlock()
	clients, err := readClients(cfg)
	if err != nil {
		return err
	}
	changed, err := edit(clients)
	if err != nil {
		return err
	}
	return writeClients(cfg, changed)
}

// validName reports whether name is 1-40 characters of [A-Za-z0-9._-].
func validName(name string) bool {
	if name == "" || len(name) > 40 {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_')
	})
}

// AddClient creates a new client and returns its one-time API key.
func (r *Relay) AddClient(cfg *config.Config, name string, providers []string, limit int) (string, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return "", fmt.Errorf("Invalid client name %q. Use up to 40 letters, digits, dots, dashes, or underscores.", name)
	}
	if limit < 0 {
		return "", errors.New("Rate limit must be 0 (unlimited) or positive.")
	}
	for _, named := range providers {
		if _, ok := r.providers.Instance(cfg, named); !ok {
			return "", fmt.Errorf("Unknown provider %q in this profile. Check configured providers in /providers.", named)
		}
	}
	key, err := newKey()
	if err != nil {
		return "", err
	}
	err = r.change(cfg, func(clients []Client) ([]Client, error) {
		if slices.ContainsFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) }) {
			return nil, fmt.Errorf("Client %q already exists. Renew its key or choose another name.", name)
		}
		return append(clients, Client{Name: name, Hash: hashOf(key), Made: time.Now(), Providers: providers, Limit: limit}), nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// RenewClient rotates the API key for an existing client.
func (r *Relay) RenewClient(cfg *config.Config, name string) (string, error) {
	key, err := newKey()
	if err != nil {
		return "", err
	}
	err = r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("Unknown relay client %q.", name)
		}
		clients[i].Hash = hashOf(key)
		return clients, nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// UpdateClient changes the named client's requests-per-minute limit when limit is not nil (0 removes the limit), and its allowed providers
// when replace is true (an empty list allows every relay provider), then starts its rate window over. Its key stays. It returns the
// client as saved.
func (r *Relay) UpdateClient(cfg *config.Config, name string, providers []string, replace bool, limit *int) (Client, error) {
	name = strings.TrimSpace(name)
	switch {
	case limit == nil && !replace:
		return Client{}, errors.New("Give a new rate limit or new providers for the relay client.")
	case limit != nil && *limit < 0:
		return Client{}, errors.New("Rate limit must be 0 (unlimited) or positive.")
	}
	if replace {
		for _, named := range providers {
			if _, ok := r.providers.Instance(cfg, named); !ok {
				return Client{}, fmt.Errorf("Unknown provider %q in this profile. Check configured providers in /providers.", named)
			}
		}
	}
	var updated Client
	err := r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("Unknown relay client %q.", name)
		}
		if limit != nil {
			clients[i].Limit = *limit
		}
		if replace {
			clients[i].Providers = slices.Clone(providers)
		}
		r.windows.Delete(cfg.Profile() + "\x00" + clients[i].Name)
		updated = clients[i]
		return clients, nil
	})
	if err != nil {
		return Client{}, err
	}
	return updated, nil
}

// RemoveClient deletes a client and clears its rate-limit state.
func (r *Relay) RemoveClient(cfg *config.Config, name string) error {
	return r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("Unknown relay client %q.", name)
		}
		r.windows.Delete(cfg.Profile() + "\x00" + clients[i].Name)
		return slices.Delete(clients, i, i+1), nil
	})
}

// holder finds the client matching key using constant-time hash comparison.
func (r *Relay) holder(cfg *config.Config, key string) (Client, bool) {
	if !strings.HasPrefix(key, relayconfig.KeyPrefix) {
		return Client{}, false
	}
	clients, err := r.Clients(cfg)
	if err != nil {
		return Client{}, false
	}
	hash := []byte(hashOf(key))
	var found Client
	ok := false
	for _, client := range clients {
		if subtle.ConstantTimeCompare(hash, []byte(client.Hash)) == 1 {
			found, ok = client, true
		}
	}
	return found, ok
}

// count records request, token, cost, and error statistics for client name.
func (r *Relay) count(cfg *config.Config, name string, usage *provider.Usage, cost float64, refused bool) {
	err := r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return c.Name == name })
		if i < 0 {
			return clients, nil
		}
		used := &clients[i].Used
		used.Requests++
		used.Last = time.Now()
		if refused {
			used.Refused++
		}
		if usage != nil {
			used.Input += usage.Input
			used.Output += usage.Output
			used.CacheRead += usage.CacheRead
			used.Reasoning += usage.Reasoning
		}
		used.Cost += cost
		return clients, nil
	})
	if err != nil {
		r.log(cfg, "Failed to record usage for "+name+": "+err.Error())
	}
}

// allow checks and records a request against the client's per-minute rate limit.
func (r *Relay) allow(cfg *config.Config, client Client) (time.Duration, bool) {
	if client.Limit <= 0 {
		return 0, true
	}
	key := cfg.Profile() + "\x00" + client.Name
	held, _ := r.windows.LoadOrStore(key, &window{})
	w := held.(*window)
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	w.sent = slices.DeleteFunc(w.sent, func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	if len(w.sent) >= client.Limit {
		return time.Minute - now.Sub(w.sent[0]), false
	}
	w.sent = append(w.sent, now)
	return 0, true
}
