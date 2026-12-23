package skills

import (
	"os"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/internal/skills"
)

// sources exposes enabled design packs as namespaced skill sources.
type sources struct {
	packs *packs.Packs
	mu    sync.Mutex
	// Last materialization error logged, deduplicated until the error changes.
	told string
}

func Register(registry *skills.Registry, p *packs.Packs) {
	registry.Register(&sources{packs: p})
}

// Ships reports that design packs are only ever namespaced, so a lookup of seeded or offered skills, such as the sync on every start,
// never writes the pack tree to disk.
func (*sources) Ships(kind skills.Kind) bool {
	return kind == skills.Namespaced
}

// Sources returns the enabled packs as namespaced sources. Every caller of namespaced sources reads skills from them right away, so the
// pack tree is written to disk here, at the first read in the process.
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
			log.Warn().Err(err).Msg("design skills: failed to materialize pack tree; design skills disabled")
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
