// Package network keeps how every connection of icebath is made: the preference for IPv4 the settings ask, applied to the one dial of the
// tree as the process starts, at each change a person makes and each time the settings are read again
package network

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	networkconfig "github.com/nickheyer/icebath/v2/internal/network/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How often the settings are read again, so an edit of config.yaml or of the variable's file takes hold without a restart
const reread = 5 * time.Second

// How the connections of this process are made, as the settings of every profile say
type Network struct {
	config *config.Config
	stop   context.CancelFunc
	done   chan struct{}
}

// Declares the settings and applies them at once, so it is made before anything of the process dials, then reads them again every few
// seconds until Close
func New(cfg *config.Config) *Network {
	networkconfig.Register(cfg)
	ctx, stop := context.WithCancel(context.Background())
	n := &Network{config: cfg, stop: stop, done: make(chan struct{})}
	cfg.Guard(networkconfig.ForceIPv4, config.Guard{Write: n.write})
	n.apply(cfg)
	go n.follow(ctx)
	return n
}

// Has the one dial of the tree follow what the settings say now
func (n *Network) apply(cfg *config.Config) {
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

// Reads the settings again every while, until ctx ends
func (n *Network) follow(ctx context.Context) {
	defer close(n.done)
	tick := time.NewTicker(reread)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			n.apply(n.config)
		}
	}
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

// Stops reading the settings again
func (n *Network) Close() error {
	n.stop()
	<-n.done
	return nil
}
