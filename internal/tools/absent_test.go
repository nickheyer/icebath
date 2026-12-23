package tools

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// away stands for a registrant whose tools are listed only while it runs: it says names may be its, the toolsets it may list, and the
// places it may bring, and counts how often it is asked what may be away.
type away struct {
	names, sets, places []string
	unnamed             bool
	asked               *int
}

func (away) Tools() []Def { return nil }

func (a away) Absent(_ *config.Config, name string, _ bool) bool {
	return slices.Contains(a.names, name)
}

func (a away) Asleep(*config.Config) ([]string, bool) {
	if a.asked != nil {
		*a.asked++
	}
	return a.sets, a.unnamed
}

func (a away) PlaceAbsent(_ *config.Config, name string) bool { return slices.Contains(a.places, name) }

// TestWhatIsAwayIsAskedOfEveryRegistrant verifies that Tools asks what may be away of the registrants registered in it and of those of a
// registry registered in it however deep, gathering the toolsets they name once each; that a check asking about many names asks what is
// asleep once; and that no place of a profile no config is given for is away.
func TestWhatIsAwayIsAskedOfEveryRegistrant(t *testing.T) {
	cfg := config.New(t.TempDir())
	asked := 0
	host := &Tools{}
	host.Registry.host = host
	inner, deeper := &Registry{}, &Registry{}
	deeper.Register(away{names: []string{"deep_tool"}, sets: []string{"research", "writing"}, places: []string{"deep_chat"}, asked: &asked})
	inner.Register(deeper)
	inner.Register(away{sets: []string{"research"}, unnamed: true, asked: &asked})
	host.Register(inner)
	host.Register(away{names: []string{"top_tool"}, sets: []string{"writing"}, places: []string{"top_chat"}, asked: &asked})
	for name, want := range map[string]bool{"deep_tool": true, "top_tool": true, "other_tool": false} {
		if got := host.Absent(cfg, name, true); got != want {
			t.Errorf("Absent(%q) = %t, want %t", name, got, want)
		}
	}
	for name, want := range map[string]bool{"deep_chat": true, "top_chat": true, "other_chat": false} {
		if got := host.placeAway(cfg, name); got != want {
			t.Errorf("placeAway(%q) = %t, want %t", name, got, want)
		}
	}
	if host.placeAway(nil, "top_chat") {
		t.Error("placeAway with no config = true, want false")
	}
	sets, unnamed := host.root().asleep(cfg)
	if !slices.Equal(sets, []string{"research", "writing"}) || !unnamed {
		t.Errorf("asleep = %v, %t, want research and writing once each, and unnamed from the nested registry", sets, unnamed)
	}
	asked = 0
	gone := host.absence(cfg)
	for range 3 {
		if sets, unnamed := gone.asleep(); len(sets) != 2 || !unnamed {
			t.Errorf("absence.asleep = %v, %t", sets, unnamed)
		}
	}
	if asked != 3 {
		t.Errorf("a check asked each registrant what is asleep %d times in all for three questions, want once each (3)", asked)
	}
}
