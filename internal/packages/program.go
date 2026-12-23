package packages

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TTL for cached non-installing Program lookups.
const programKept = 2 * time.Second

// Maximum cached entries in Packages.lookups.
const programsKept = 256

// programKey identifies a cached non-installing Program lookup.
type programKey struct {
	profile, name, command, path string
}

// programLookup deduplicates concurrent non-installing Program lookups.
type programLookup struct {
	done  chan struct{}
	found string
	at    time.Time
}

// Program returns the executable path for command in the profile environment or package store, optionally installing if allowed.
func (h *Packages) Program(ctx context.Context, cfg *config.Config, name, command string, install bool) string {
	if install {
		return h.program(ctx, cfg, name, command, true)
	}
	key := programKey{profile: cfg.Profile(), name: name, command: command, path: os.Getenv("PATH")}
	h.looking.Lock()
	if h.lookups == nil {
		h.lookups = map[programKey]*programLookup{}
	}
	if found, ok := h.lookups[key]; ok {
		select {
		case <-found.done:
			if time.Since(found.at) < programKept {
				h.looking.Unlock()
				return found.found
			}
		default:
			h.looking.Unlock()
			<-found.done
			return found.found
		}
	}
	if len(h.lookups) >= programsKept {
		h.evictLookups()
	}
	lookup := &programLookup{done: make(chan struct{})}
	h.lookups[key] = lookup
	h.looking.Unlock()
	lookup.found = h.program(ctx, cfg, name, command, false)
	lookup.at = time.Now()
	close(lookup.done)
	return lookup.found
}

// evictLookups removes expired or excess entries from h.lookups (caller must hold h.looking).
func (h *Packages) evictLookups() {
	for key, lookup := range h.lookups {
		select {
		case <-lookup.done:
			if time.Since(lookup.at) >= programKept {
				delete(h.lookups, key)
			}
		default:
		}
	}
	for key, lookup := range h.lookups {
		if len(h.lookups) < programsKept {
			return
		}
		select {
		case <-lookup.done:
			delete(h.lookups, key)
		default:
		}
	}
}

// forgetPrograms clears cached Program lookups after package installs or removals.
func (h *Packages) forgetPrograms() {
	h.looking.Lock()
	defer h.looking.Unlock()
	clear(h.lookups)
}

// program resolves command on the profile PATH or falls back to Stored.
func (h *Packages) program(ctx context.Context, cfg *config.Config, name, command string, install bool) string {
	env := h.spawned(cfg)
	if found := Which(command, env[pathKey(env)]); found != "" {
		return found
	}
	found, err := h.Stored(ctx, cfg, name, install)
	if err != nil && install {
		log.Warn().Str("package", name).Err(err).Msg("Failed to install package on demand")
	}
	return found
}

// Stored returns the binary path for package name in the store, installing on demand when install is true.
func (h *Packages) Stored(ctx context.Context, cfg *config.Config, name string, install bool) (string, error) {
	if got, err := h.Installed(name, false); err == nil && got != nil && got.Binary != "" {
		return got.Binary, nil
	}
	if !install {
		return "", fmt.Errorf("%s is not installed. /programs install %s installs it.", name, name)
	}
	if _, err := h.Ensure(ctx, cfg, name, Ensuring{}); err != nil {
		return "", err
	}
	got, err := h.Installed(name, false)
	switch {
	case err != nil:
		return "", err
	case got == nil || got.Binary == "":
		return "", fmt.Errorf("%s is installed, but its binary was not found at the expected path. /programs check %s reinstalls it.", name,
			name)
	}
	return got.Binary, nil
}

// Provide explicitly installs and verifies package name and returns its binary path.
func (h *Packages) Provide(ctx context.Context, cfg *config.Config, name string) (string, error) {
	defer h.forgetPrograms()
	if _, err := h.Ensure(ctx, cfg, name, Ensuring{Explicit: true}); err != nil {
		return "", err
	}
	got, err := h.Installed(name, false)
	if err != nil {
		return "", err
	}
	if got == nil || got.Binary == "" {
		return "", fmt.Errorf("%s is installed, but its binary was not found at the expected path. /programs check %s reinstalls it.", name,
			name)
	}
	return got.Binary, nil
}
