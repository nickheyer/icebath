package speech

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Profiles copies STT, TTS, and voice settings from the launch profile when creating a new profile.
type Profiles struct {
	Config *config.Config
}

// Delete is a no-op because per-profile speech state lives inside the profile directory.
func (Profiles) Delete(string) error {
	return nil
}

func (p Profiles) Made(making profile.Making) ([]string, error) {
	if making.Bare || making.Launch == "" {
		return nil, nil
	}
	launch, target := p.Config.In(making.Launch).Held(false), p.Config.In(making.Profile)
	for _, key := range []string{speechconfig.STT, speechconfig.TTS, speechconfig.Voice} {
		held, ok := launch[key].(map[string]any)
		if !ok || len(held) == 0 || p.Config.Global(key) || target.Holds(key) {
			continue
		}
		if err := target.Set(key, held); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
