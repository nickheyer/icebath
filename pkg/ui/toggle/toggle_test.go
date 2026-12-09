package toggle

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// TestEachToggleCyclesItsValues checks alpha's switches: the value that each word after /timestamps, /battery, /mouse, /statusbar,
// /density, /verbose, /detail and /indicator sets. Each cycle returns to its start, and a refused word leaves the value unchanged.
func TestEachToggleCyclesItsValues(t *testing.T) {
	for _, c := range []struct {
		word      string
		now, want bool
		ok        bool
	}{{"", false, true, true}, {"toggle", true, false, true}, {"on", false, true, true}, {"off", true, false, true}, {"ON", false, true, true},
		{"status", true, true, false}, {"maybe", false, false, false}} {
		if got, ok := Flag(c.word, c.now); got != c.want || ok != c.ok {
			t.Errorf("Flag(%q, %v) = %v, %v; want %v, %v", c.word, c.now, got, ok, c.want, c.ok)
		}
	}
	cycles := []struct {
		name  string
		turn  func(word, now string) (string, bool)
		start string
		round []string
	}{
		{"mouse", Mouse, display.MouseAll, []string{display.MouseOff, display.MouseAll}},
		{"status bar", StatusBar, display.StatusBottom, []string{display.StatusOff, display.StatusTop, display.StatusOff}},
		{"density", Density, display.DensityDense, []string{display.DensityComfortable, display.DensityCompact, display.DensityComfortable}},
		{"tool lines", Progress, display.ProgressAll, []string{display.ProgressVerbose, display.ProgressOff, display.ProgressNew,
			display.ProgressAll}},
		{"indicator", Indicator, display.IndicatorUnicode, []string{display.IndicatorEmoji, display.IndicatorASCII, display.IndicatorUnicode}},
	}
	for _, c := range cycles {
		now := c.start
		for _, want := range c.round {
			next, ok := c.turn("", now)
			if !ok || next != want {
				t.Errorf("the %s goes from %s to %q, want %s", c.name, now, next, want)
			}
			now = next
		}
		if kept, ok := c.turn("nonsense", now); ok || kept != now {
			t.Errorf("the %s took a word it does not know: %q, %v", c.name, kept, ok)
		}
	}
	for word, want := range map[string]string{"wheel": display.MouseClicks, "buttons": display.MouseClicks, "scroll": display.MouseClicks,
		"on": display.MouseAll, "any": display.MouseAll, "off": display.MouseOff} {
		if got, _ := Mouse(word, display.MouseOff); got != want {
			t.Errorf("/mouse %s sets %s, want %s", word, got, want)
		}
	}
	for word, want := range map[string]string{"on": display.StatusTop, "top": display.StatusTop, "bottom": display.StatusBottom,
		"off": display.StatusOff} {
		if got, _ := StatusBar(word, display.StatusBottom); got != want {
			t.Errorf("/statusbar %s sets %s, want %s", word, got, want)
		}
	}
	for word, want := range map[string]string{"on": display.DensityCompact, "off": display.DensityComfortable, "dense": display.DensityDense} {
		if got, _ := Density(word, display.DensityComfortable); got != want {
			t.Errorf("/density %s sets %s, want %s", word, got, want)
		}
	}
	for words, want := range map[string]struct {
		level   string
		session bool
		ok      bool
	}{"": {"", false, true}, "minimal": {display.DetailMinimal, false, true}, "everything --session": {display.DetailEverything, true, true},
		"--session detailed": {display.DetailDetailed, true, true}, "normal minimal": {"", false, false}, "loud": {"", false, false}} {
		level, session, ok := Detail(words)
		if level != want.level || session != want.session || ok != want.ok {
			t.Errorf("/detail %s asks for %q, %v, %v", words, level, session, ok)
		}
	}
	if frames := Spinner(display.IndicatorEmoji); len(frames) != 16 || frames[0] != frames[1] || frames[1] == frames[2] {
		t.Errorf("the moon turns through %v", frames)
	}
	if frames := Spinner(display.IndicatorASCII); !slices.Equal(frames, []string{"|", "/", "-", `\`}) {
		t.Errorf("the strokes are %v", frames)
	}
	if Spinner(display.IndicatorUnicode) != nil {
		t.Error("the current style's wheel was replaced")
	}
}
