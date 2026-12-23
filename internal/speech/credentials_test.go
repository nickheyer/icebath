package speech

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// profiled registers a voice available only for the "work" profile.
type profiled struct{}

func (profiled) Voices(cfg *config.Config) []Voice {
	if cfg.Profile() != "work" {
		return nil
	}
	return []Voice{{Name: "work-voice", Setup: Setup{Keys: []string{"SAMPLE_WORK_KEY"}}}}
}

func (profiled) Recognizers(*config.Config) []Recognizer { return nil }
func (profiled) Engines(*config.Config) []Engine         { return nil }

func TestTheKeysOfSpeechAreEachListedOnce(t *testing.T) {
	base := config.New(t.TempDir())
	t.Cleanup(func() { base.Close() })
	var r Registry
	r.Register(Services{
		Speakers:    []Voice{{Name: "cloud", Setup: Setup{Keys: []string{"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY"}}}, {Name: "local", Local: true}},
		Recognizing: []Recognizer{{Name: "hearing", Setup: Setup{Keys: []string{"SAMPLE_SHARED_KEY", "", "SAMPLE_HEARING_KEY"}}}},
		Waking:      []Engine{{Name: "open", Open: true}},
	})
	r.Register(profiled{})
	// Voice keys precede recognizer keys, shared keys appear once, and no wake key is listed without a keyed wake engine.
	if got, want := r.CredentialEnv(base.In("home")), []string{"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY"}; !slices.Equal(got, want) {
		t.Errorf("CredentialEnv(home) = %q, want %q", got, want)
	}
	nested := &Registry{}
	nested.Register(Services{
		// Shadowed voice keys are ignored when an earlier voice claims the same name.
		Speakers:    []Voice{{Name: "cloud", Setup: Setup{Keys: []string{"SAMPLE_SHADOWED_KEY"}}}},
		Recognizing: []Recognizer{{Name: "other", Setup: Setup{Keys: []string{"SAMPLE_VOICE_KEY"}}}},
		Waking:      []Engine{{Name: "keyed", KeyEnv: "SAMPLE_WAKE_KEY"}, {Name: "also-keyed", KeyEnv: "SAMPLE_WAKE_KEY"}},
	})
	r.Register(nested)
	// Profile-specific voices add their keys, and keyed wake engines append their shared wake key once.
	for profile, want := range map[string][]string{
		"home": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY", "SAMPLE_WAKE_KEY"},
		"work": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_WORK_KEY", "SAMPLE_HEARING_KEY", "SAMPLE_WAKE_KEY"},
	} {
		if got := r.CredentialEnv(base.In(profile)); !slices.Equal(got, want) {
			t.Errorf("CredentialEnv(%s) = %q, want %q", profile, got, want)
		}
	}
	var none Registry
	if got := none.CredentialEnv(base.In("home")); len(got) != 0 {
		t.Errorf("empty registry CredentialEnv = %q, want empty", got)
	}
}
