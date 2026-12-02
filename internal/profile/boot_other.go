//go:build !linux

package profile

import "github.com/nickheyer/icebath/v2/internal/server"

// What this process finds as it starts from the container image of icebath, which is Linux alone: the zero Boot here
func Booted(bool) (Boot, error) {
	return Boot{}, nil
}

// Hands nothing to an account here, where no process starts from the container image of icebath: the zero account, which becomes no one
func (p *Profiles) Hand(boot Boot) server.Account {
	p.mu.Lock()
	p.boot = boot
	p.mu.Unlock()
	return server.Account{}
}

// The start of the process that prepared the container this one runs in, which no container here has
func (p *Profiles) Prepared() (Boot, bool) {
	return Boot{}, false
}

// Keeps nothing of the start, which prepared no container here
func (p *Profiles) record() {}

// Whether the folder is a mount point of its own, which only Linux tells through a file: false here
func Mounted(string) bool {
	return false
}
