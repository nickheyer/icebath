package speech

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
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
	// Voice keys precede recognizer keys, shared keys appear once, and the Picovoice key is omitted without a keyed wake engine.
	if got, want := r.CredentialEnv(base.In("home")), []string{"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY"}; !slices.Equal(got, want) {
		t.Errorf("CredentialEnv(home) = %q, want %q", got, want)
	}
	nested := &Registry{}
	nested.Register(Services{
		// Shadowed voice keys are ignored when an earlier voice claims the same name.
		Speakers:    []Voice{{Name: "cloud", Setup: Setup{Keys: []string{"SAMPLE_SHADOWED_KEY"}}}},
		Recognizing: []Recognizer{{Name: "other", Setup: Setup{Keys: []string{"SAMPLE_VOICE_KEY"}}}},
		Waking:      []Engine{{Name: "keyed", Key: true}, {Name: "also-keyed", Key: true}},
	})
	r.Register(nested)
	// Profile-specific voices add their keys, and keyed wake engines append the Picovoice key once.
	for profile, want := range map[string][]string{
		"home": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY", speechconfig.AccessKeyEnv},
		"work": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_WORK_KEY", "SAMPLE_HEARING_KEY", speechconfig.AccessKeyEnv},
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
