package skills

import (
	"os"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// The skills of the design packs that are on, each pack's served in place from the tree under its name
type sources struct {
	packs *packs.Packs
	mu    sync.Mutex
	// What went wrong writing the tree the last time, told once until it changes
	told string
}

func Register(registry *skills.Registry, p *packs.Packs) {
	registry.Register(&sources{packs: p})
}

func (s *sources) Sources(cfg *config.Config) []skills.Source {
	var on []string
	for _, name := range packs.Names {
		if packs.On(cfg, name) {
			on = append(on, name)
		}
	}
	if len(on) == 0 {
		return nil
	}
	tree, err := s.packs.Tree(cfg)
	if err != nil {
		s.mu.Lock()
		if s.told != err.Error() {
			s.told = err.Error()
			log.Warn().Err(err).Msg("design skills: the tree they are served from could not be written, so they are left out")
		}
		s.mu.Unlock()
		return nil
	}
	folders := map[string]string{
		packs.EGM:        tree.Host(payload.EGMHost),
		packs.Hallmark:   tree.Payload("hallmark"),
		packs.Impeccable: tree.Host(payload.ImpeccableHost),
	}
	out := make([]skills.Source, 0, len(on))
	for _, name := range on {
		out = append(out, skills.Source{Name: name, Kind: skills.Namespaced, Files: os.DirFS(folders[name]), Dir: folders[name]})
	}
	return out
}
