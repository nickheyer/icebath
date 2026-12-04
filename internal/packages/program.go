package packages

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// How long an answer of Program that installs nothing is kept, so a program a user puts on the search path meanwhile is found once it
// passed
const programKept = 2 * time.Second

// Most answers of Program kept at once
const programsKept = 256

// What a lookup of a program that installs nothing is of: the profile, the package and the command, and the search path of this process
type programKey struct {
	profile, name, command, path string
}

// One lookup of a program: done closes once its answer is made, and when, so a caller asking meanwhile waits for it rather than looking again
type programLookup struct {
	done  chan struct{}
	found string
	at    time.Time
}

// Program a feature runs for the profile: the one of the command's name on the search path of the profile's commands, which it runs with,
// otherwise the package's in the store, otherwise, when asked and the profile allows installs on demand, the package installed now. Empty
// when there is none. An answer that installs nothing is kept for programKept, one lookup of it made at a time, and forgotten once anything
// installs or removes a program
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

// Drops the answers of Program kept past programKept, and every one made when that leaves too many. Held under looking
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

// Forgets every answer of Program kept, as a program was installed or removed. A lookup under way answers its own callers alone
func (h *Packages) forgetPrograms() {
	h.looking.Lock()
	defer h.looking.Unlock()
	clear(h.lookups)
}

// Program as Program finds it, looked up now
func (h *Packages) program(ctx context.Context, cfg *config.Config, name, command string, install bool) string {
	env := h.spawned(cfg)
	if found := Which(command, env[pathKey(env)]); found != "" {
		return found
	}
	found, err := h.Stored(ctx, cfg, name, install)
	if err != nil && install {
		log.Warn().Str("package", name).Err(err).Msg("A package could not be installed on demand")
	}
	return found
}

// File of the package in the store a feature uses, such as a library it loads that no search path holds: the one installed, otherwise, when
// asked and the profile allows installs on demand, the package installed now. Why there is none when there is none
func (h *Packages) Stored(ctx context.Context, cfg *config.Config, name string, install bool) (string, error) {
	if got, err := h.Installed(name, false); err == nil && got != nil && got.Binary != "" {
		return got.Binary, nil
	}
	if !install {
		return "", fmt.Errorf("%s is not installed. Install it in /programs.", name)
	}
	if _, err := h.Ensure(ctx, cfg, name, Ensuring{}); err != nil {
		return "", err
	}
	got, err := h.Installed(name, false)
	switch {
	case err != nil:
		return "", err
	case got == nil || got.Binary == "":
		return "", fmt.Errorf("%s is installed, but its file is not where icebath looks for it. Install it again in /programs.", name)
	}
	return got.Binary, nil
}

// Installs a package as a user asked, its entry hashed again and repaired, and answers its program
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
		return "", fmt.Errorf("%s is installed, but its program is not where icebath looks for it. Install it again in /programs.", name)
	}
	return got.Binary, nil
}
