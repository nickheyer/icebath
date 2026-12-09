//go:build !linux

package profile

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/server"
)

// What this process finds as it starts from the container image of icebath, which is Linux alone: the zero Boot here
func Booted(bool) (Boot, error) {
	return Boot{}, nil
}

// Hands nothing to an account here, where no process starts from the container image of icebath: the zero account, which becomes no one
func (p *Profiles) Hand(_ context.Context, boot Boot) server.Account {
	p.mu.Lock()
	p.boot = boot
	p.mu.Unlock()
	return server.Account{}
}

// Prepared returns false, because a start on this platform never prepares a container
func (p *Profiles) Prepared() (Boot, bool) {
	return Boot{}, false
}

// record does nothing, because a start on this platform never prepares a container
func (p *Profiles) record() {}

// Whether the folder is a mount point of its own, which only Linux tells through a file: false here
func Mounted(string) bool {
	return false
}
