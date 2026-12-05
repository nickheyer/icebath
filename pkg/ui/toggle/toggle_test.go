package toggle

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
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
		{"mouse", Mouse, wm.MouseAll, []string{wm.MouseOff, wm.MouseAll}},
		{"status bar", StatusBar, StatusBottom, []string{StatusOff, StatusTop, StatusOff}},
		{"density", Density, DensityDense, []string{DensityComfortable, DensityCompact, DensityComfortable}},
		{"tool lines", Progress, ProgressAll, []string{ProgressVerbose, ProgressOff, ProgressNew, ProgressAll}},
		{"indicator", Indicator, IndicatorUnicode, []string{IndicatorEmoji, IndicatorASCII, IndicatorUnicode}},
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
	for word, want := range map[string]string{"wheel": wm.MouseClicks, "buttons": wm.MouseClicks, "scroll": wm.MouseClicks, "on": wm.MouseAll,
		"any": wm.MouseAll, "off": wm.MouseOff} {
		if got, _ := Mouse(word, wm.MouseOff); got != want {
			t.Errorf("/mouse %s sets %s, want %s", word, got, want)
		}
	}
	for word, want := range map[string]string{"on": StatusTop, "top": StatusTop, "bottom": StatusBottom, "off": StatusOff} {
		if got, _ := StatusBar(word, StatusBottom); got != want {
			t.Errorf("/statusbar %s sets %s, want %s", word, got, want)
		}
	}
	for word, want := range map[string]string{"on": DensityCompact, "off": DensityComfortable, "dense": DensityDense} {
		if got, _ := Density(word, DensityComfortable); got != want {
			t.Errorf("/density %s sets %s, want %s", word, got, want)
		}
	}
	for words, want := range map[string]struct {
		level   string
		session bool
		ok      bool
	}{"": {"", false, true}, "minimal": {DetailMinimal, false, true}, "everything --session": {DetailEverything, true, true},
		"--session detailed": {DetailDetailed, true, true}, "normal minimal": {"", false, false}, "loud": {"", false, false}} {
		level, session, ok := Detail(words)
		if level != want.level || session != want.session || ok != want.ok {
			t.Errorf("/detail %s asks for %q, %v, %v", words, level, session, ok)
		}
	}
	for _, level := range Details {
		parts, ok := Of(level)
		if !ok || Level(parts) != level {
			t.Errorf("the parts of %s spell %s", level, Level(parts))
		}
	}
	if parts, _ := Of(DetailMinimal); parts.Progress != ProgressOff || parts.Reasoning != FoldHidden || parts.Open {
		t.Errorf("minimal sets %+v", parts)
	}
	if level := Level(Preset{Progress: ProgressNew, Reasoning: FoldOpen}); level != DetailCustom {
		t.Errorf("a preset that matches none of the levels spells %s, want %s", level, DetailCustom)
	}
	if frames := Spinner(IndicatorEmoji); len(frames) != 16 || frames[0] != frames[1] || frames[1] == frames[2] {
		t.Errorf("the moon turns through %v", frames)
	}
	if frames := Spinner(IndicatorASCII); !slices.Equal(frames, []string{"|", "/", "-", `\`}) {
		t.Errorf("the strokes are %v", frames)
	}
	if Spinner(IndicatorUnicode) != nil {
		t.Error("the current style's wheel was replaced")
	}
}
