package speech

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Speech services of one profile alone, as the extensions of a profile bring them: a voice that only the profile named work has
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
	// The keys of the voices come before those of the recognizers, a key two services share listed once, and with no wake engine that
	// needs it the Picovoice key is not listed
	if got, want := r.CredentialEnv(base.In("home")), []string{"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY"}; !slices.Equal(got, want) {
		t.Errorf("the keys of speech for home are %q, want %q", got, want)
	}
	nested := &Registry{}
	nested.Register(Services{
		// A voice of a name an earlier voice took is no voice of the profile, so its key is not listed
		Speakers:    []Voice{{Name: "cloud", Setup: Setup{Keys: []string{"SAMPLE_SHADOWED_KEY"}}}},
		Recognizing: []Recognizer{{Name: "other", Setup: Setup{Keys: []string{"SAMPLE_VOICE_KEY"}}}},
		Waking:      []Engine{{Name: "keyed", Key: true}, {Name: "also-keyed", Key: true}},
	})
	r.Register(nested)
	// The voice only the work profile has adds its key there, and the wake engines of a nested registry that need the Picovoice key add
	// it once, after every key of a voice or a recognizer
	for profile, want := range map[string][]string{
		"home": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_HEARING_KEY", speechconfig.AccessKeyEnv},
		"work": {"SAMPLE_VOICE_KEY", "SAMPLE_SHARED_KEY", "SAMPLE_WORK_KEY", "SAMPLE_HEARING_KEY", speechconfig.AccessKeyEnv},
	} {
		if got := r.CredentialEnv(base.In(profile)); !slices.Equal(got, want) {
			t.Errorf("the keys of speech for %s are %q, want %q", profile, got, want)
		}
	}
	var none Registry
	if got := none.CredentialEnv(base.In("home")); len(got) != 0 {
		t.Errorf("speech with no services lists the keys %q", got)
	}
}
