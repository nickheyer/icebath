package profile

import (
	"context"

	"github.com/rs/zerolog/log"
)

// Runs the work, such as a restore writing over what icebath keeps of the profiles, while every rename and delete of every icebath of this
// computer waits for it. Nothing is done while something is under way in one of the profiles, such as a run, which the refusal names, nor
// while other windows work on them unless the one asking says to go ahead: the count of those windows then, and no error. What runs for
// the profiles is stopped before the work, as before a rename, each feature taking them up again on its own once their files are back
func (p *Profiles) Hold(names []string, by Asking, work func() error) (int, error) {
	p.moving.Lock()
	defer p.moving.Unlock()
	unlock, err := p.lockMoving(context.Background(), movingWait)
	if err != nil {
		return 0, err
	}
	defer unlock()
	windows := p.Windows(by.Window)
	others := 0
	for _, name := range names {
		if !p.Exists(name) {
			continue
		}
		if why := p.Registry.Holds(name); why != "" {
			return 0, &ValueError{why}
		}
		others += windows[name]
	}
	if others > 0 && !by.Others {
		return others, nil
	}
	for _, name := range names {
		if !p.Exists(name) {
			continue
		}
		if err := p.Registry.Stop(name); err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Some of what runs for a profile could not be stopped before its files were written over")
		}
	}
	return 0, work()
}
