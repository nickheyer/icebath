//go:build !linux

package profile

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// Booted returns a zero Boot on non-Linux platforms where the container image setup does not apply.
func Booted(bool) (Boot, error) {
	return Boot{}, nil
}

// Hand returns a zero Account on non-Linux platforms without container privilege dropping.
func (p *Profiles) Hand(_ context.Context, boot Boot) server.Account {
	p.mu.Lock()
	p.boot = boot
	p.mu.Unlock()
	return server.Account{}
}

// Runtime does nothing on non-Linux platforms, which have no container image runtime dir to prepare.
func (p *Profiles) Runtime() {}

// Prepared returns false on non-Linux platforms.
func (p *Profiles) Prepared() (Boot, bool) {
	return Boot{}, false
}

// record is a no-op on non-Linux platforms.
func (p *Profiles) record() {}

// leftBoot is a no-op on non-Linux platforms.
func (p *Profiles) leftBoot() {}

// Mounted returns false on non-Linux platforms.
func Mounted(string) bool {
	return false
}
