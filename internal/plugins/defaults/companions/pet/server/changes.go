package server

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// signature summarizes what a client shows of a profile's pet: which pet, whether it is shown, and its size.
func signature(cfg *config.Config) string {
	return fmt.Sprint(strings.TrimSpace(cfg.GetString(petconfig.Chosen)), "\x00", cfg.GetBool(petconfig.Enabled), "\x00", size(cfg))
}

// changed raises a pet change for cfg's profile, or for every profile when cfg is nil, and records the profile's pet as told so the
// settings watcher does not raise the same change again.
func (s *service) changed(cfg *config.Config, names ...string) {
	if s.changes == nil {
		return
	}
	who := ""
	if cfg != nil {
		who = cfg.Profile()
		s.seenMu.Lock()
		s.seen[who] = signature(cfg)
		s.seenMu.Unlock()
	}
	s.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, Profile: who, IDs: names})
}

// noticed raises a pet change for each profile whose pet settings moved outside the pet service, such as an edit in /settings or a
// write by another icebath process. The config watcher calls it after any config file changed, and follow calls it once as the watcher
// starts. A profile seen for the first time is only recorded.
func (s *service) noticed() {
	names, err := profile.Names(s.config)
	if err != nil {
		return
	}
	var moved []string
	s.seenMu.Lock()
	for _, name := range names {
		now := signature(s.config.In(name))
		if before, known := s.seen[name]; known && before != now {
			moved = append(moved, name)
		}
		s.seen[name] = now
	}
	s.seenMu.Unlock()
	for _, name := range moved {
		s.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, Profile: name})
	}
}
