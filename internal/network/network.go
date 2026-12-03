// Package network keeps how every connection of icebath is made: the preference for IPv4 the settings ask, applied to the one dial of the
// tree as the process starts, at each change a person makes and each time anything the settings come from changes
package network

import (
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	networkconfig "github.com/nickheyer/icebath/v2/internal/network/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How the connections of this process are made, as the settings of every profile say
type Network struct {
	config *config.Config
	// Ends the following of the settings
	unfollow func()
	// Held while the setting is read and applied, so of two applies at once the one that read last applies last
	applying sync.Mutex
}

// Declares the settings and applies them at once, so it is made before anything of the process dials, then again each time anything the
// settings come from changes, such as an edit of config.yaml or of the variable's file, until Close. The following starts before the
// first read, so a change between the two is applied by the follower
func New(cfg *config.Config) *Network {
	networkconfig.Register(cfg)
	n := &Network{config: cfg}
	cfg.Guard(networkconfig.ForceIPv4, config.Guard{Write: n.write})
	n.unfollow = cfg.Follow(func() { n.apply(cfg) })
	n.apply(cfg)
	return n
}

// Has the one dial of the tree follow what the settings say now
func (n *Network) apply(cfg *config.Config) {
	n.applying.Lock()
	defer n.applying.Unlock()
	httpx.PreferIPv4(cfg.GetBool(networkconfig.ForceIPv4))
}

// A person's change of Prefer IPv4, kept and applied the moment it is kept, wherever it was made
func (n *Network) write(cfg *config.Config, key string, value any) (bool, error) {
	if err := cfg.Set(key, value); err != nil {
		return true, err
	}
	n.apply(cfg)
	return true, nil
}

// Whether every connection of icebath tries IPv4 first now
func (n *Network) IPv4() bool {
	return httpx.IPv4()
}

// Turns Prefer IPv4 on and applies it, as a repair of the doctor does: what it did, in a sentence
func (n *Network) PreferIPv4() (string, error) {
	if err := n.config.Change(networkconfig.ForceIPv4, true); err != nil {
		return "", err
	}
	n.apply(n.config)
	return "Prefer IPv4 is on: every connection icebath opens tries IPv4 first from now on.", nil
}

// Stops following the settings
func (n *Network) Close() error {
	n.unfollow()
	return nil
}
