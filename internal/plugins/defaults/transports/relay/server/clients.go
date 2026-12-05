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

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// A program of the user's that holds a key of the relay: its name, the key kept only as its SHA-256, what it may reach and what it used
type Client struct {
	Name string    `json:"name"`
	Hash string    `json:"hash"`
	Made time.Time `json:"made"`
	// Providers it may reach among those the relay offers, every one when empty
	Providers []string `json:"providers,omitempty"`
	// Requests it may send a minute, no limit at zero
	Limit int  `json:"limit,omitempty"`
	Used  Used `json:"used"`
}

// What a client used since it was made
type Used struct {
	Requests, Refused                   int64
	Input, Output, CacheRead, Reasoning int64
	// Dollars its requests took where the prices of their models are known
	Cost float64
	Last time.Time
}

// File of the profile the clients are kept in
func clientsPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), relayconfig.Folder, relayconfig.ClientsName)
}

// File of the profile the clients are kept in, as the audit and the backup name it
func ClientsPath(cfg *config.Config) string {
	return clientsPath(cfg)
}

// Mark a key is known by: its SHA-256 in hex
func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// A new key: the relay's start and 32 random bytes
func newKey() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return relayconfig.KeyPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// The clients of the profile, in the order they were made. None when the file is not there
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
		return nil, fmt.Errorf("The clients of the relay in %s do not read: %v. Remove the file to start again.", clientsPath(cfg), err)
	}
	return clients, nil
}

// Writes the clients, readable by the user alone
func writeClients(cfg *config.Config, clients []Client) error {
	data, err := json.MarshalIndent(clients, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(clientsPath(cfg), data, 0o600)
}

// Changes the clients of the profile under the lock, written once the change is made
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

// A name a client may take: letters, digits, dots, dashes and underscores, at most 40
func validName(name string) bool {
	if name == "" || len(name) > 40 {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_')
	})
}

// Makes a client of the name, held to the providers and the requests a minute given, and answers its key, which is never shown again
func (r *Relay) AddClient(cfg *config.Config, name string, providers []string, limit int) (string, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return "", fmt.Errorf("%q can't name a client. Use letters, digits, dots, dashes and underscores, at most 40.", name)
	}
	if limit < 0 {
		return "", errors.New("A client's requests a minute are 0 for no limit, or more.")
	}
	for _, named := range providers {
		if _, ok := r.providers.Instance(cfg, named); !ok {
			return "", fmt.Errorf("The profile has no provider named %s. Its providers are in /providers.", named)
		}
	}
	key, err := newKey()
	if err != nil {
		return "", err
	}
	err = r.change(cfg, func(clients []Client) ([]Client, error) {
		if slices.ContainsFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) }) {
			return nil, fmt.Errorf("A client named %s is there already. Renew its key, or pick another name.", name)
		}
		return append(clients, Client{Name: name, Hash: hashOf(key), Made: time.Now(), Providers: providers, Limit: limit}), nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// Makes the client of the name a new key, the old one refused from now on, and answers it
func (r *Relay) RenewClient(cfg *config.Config, name string) (string, error) {
	key, err := newKey()
	if err != nil {
		return "", err
	}
	err = r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("The relay has no client named %s.", name)
		}
		clients[i].Hash = hashOf(key)
		return clients, nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// Removes the client of the name, whose key is refused from now on
func (r *Relay) RemoveClient(cfg *config.Config, name string) error {
	return r.change(cfg, func(clients []Client) ([]Client, error) {
		i := slices.IndexFunc(clients, func(c Client) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("The relay has no client named %s.", name)
		}
		r.windows.Delete(cfg.Profile() + "\x00" + clients[i].Name)
		return slices.Delete(clients, i, i+1), nil
	})
}

// The client whose key this is, compared in constant time with every client's. false for a key of none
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

// Counts a request of the client: what it used, what it cost where known, and whether it was refused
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
		r.log(cfg, "A request from "+name+" could not be counted: "+err.Error())
	}
}

// Whether the client may send a request now under its limit, and when it may when it may not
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
