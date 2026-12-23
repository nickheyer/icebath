// Package network manages global connection settings such as IPv4 preference and synchronizes them with config changes.
package network

import (
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	networkconfig "github.com/lotekrelay/icebath/v2/internal/network/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Network applies global connection settings from config to httpx.
type Network struct {
	config *config.Config
	// Serializes reading and applying ForceIPv4 so concurrent updates apply in order.
	applying sync.Mutex
	// Guards unfollow and closed.
	mu sync.Mutex
	// Unsubscribes the config change watcher, nil until Follow.
	unfollow func()
	// Set by Close, so a Follow that comes after it follows nothing.
	closed bool
}

// New registers network settings and the write guard that applies a written IPv4 preference at once. Start applies the preference from
// config, and Follow keeps it current as config changes.
func New(cfg *config.Config) *Network {
	networkconfig.Register(cfg)
	n := &Network{config: cfg}
	cfg.Guard(networkconfig.ForceIPv4, config.Guard{Write: n.write})
	return n
}

// Start applies the IPv4 preference from config once, and Follow keeps it current as config changes. The preference reaches only the
// connections icebath's own transports dial, never http.DefaultTransport of the program icebath runs in.
func (n *Network) Start() {
	n.apply(n.config)
}

// Follow keeps the IPv4 preference current as config changes until Close, and applies it again once the watcher runs, so a change made
// since Start is not missed. Repeated calls do nothing, and so does a call after Close.
func (n *Network) Follow() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.unfollow != nil || n.closed {
		return
	}
	// The watcher starts before the preference is read, so a change that lands while it is read is applied again.
	n.unfollow = n.config.Follow(func() { n.apply(n.config) })
	n.apply(n.config)
}

// apply updates httpx's global IPv4 preference from cfg.
func (n *Network) apply(cfg *config.Config) {
	n.applying.Lock()
	defer n.applying.Unlock()
	httpx.PreferIPv4(cfg.GetBool(networkconfig.ForceIPv4))
}

// write persists ForceIPv4 changes and applies them immediately.
func (n *Network) write(cfg *config.Config, key string, value any) (bool, error) {
	if err := cfg.Set(key, value); err != nil {
		return true, err
	}
	n.apply(cfg)
	return true, nil
}

// IPv4 reports whether IPv4 is currently preferred over IPv6.
func (n *Network) IPv4() bool {
	return httpx.IPv4()
}

// PreferIPv4 enables ForceIPv4 in config and applies it immediately.
func (n *Network) PreferIPv4() (string, error) {
	if err := n.config.Change(networkconfig.ForceIPv4, true); err != nil {
		return "", err
	}
	n.apply(n.config)
	return "Enabled Prefer IPv4: new connections will try IPv4 addresses first.", nil
}

// Close stops watching config changes, when Follow started watching them.
func (n *Network) Close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closed = true
	if n.unfollow != nil {
		n.unfollow()
		n.unfollow = nil
	}
	return nil
}
