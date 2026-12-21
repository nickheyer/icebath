package display

import "testing"

// TestEachDetailLevelSetsItsParts verifies Preset/Level round-tripping, DetailMinimal defaults, and DetailCustom fallback.
func TestEachDetailLevelSetsItsParts(t *testing.T) {
	for _, level := range Details {
		parts, ok := Preset(level)
		if !ok || Level(parts) != level {
			t.Errorf("Level(Preset(%s)) = %s, want %s", level, Level(parts), level)
		}
	}
	if parts, _ := Preset(DetailMinimal); parts.Progress != ProgressOff || parts.Reasoning != FoldHidden || parts.Open {
		t.Errorf("Preset(DetailMinimal) = %+v", parts)
	}
	if level := Level(Parts{Progress: ProgressNew, Reasoning: FoldOpen}); level != DetailCustom {
		t.Errorf("Level(custom parts) = %s, want %s", level, DetailCustom)
	}
}

// Verify display switch argument parsing, cycling, and rejection of invalid inputs.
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
		{"mouse", Mouse, MouseAll, []string{MouseOff, MouseAll}},
		{"status bar", StatusBar, StatusBottom, []string{StatusOff, StatusTop, StatusOff}},
		{"density", Density, DensityDense, []string{DensityComfortable, DensityCompact, DensityComfortable}},
		{"tool lines", Progress, ProgressAll, []string{ProgressVerbose, ProgressOff, ProgressNew,
			ProgressAll}},
		{"indicator", Indicator, IndicatorUnicode, []string{IndicatorEmoji, IndicatorASCII, IndicatorUnicode}},
	}
	for _, c := range cycles {
		now := c.start
		for _, want := range c.round {
			next, ok := c.turn("", now)
			if !ok || next != want {
				t.Errorf("%s cycled from %s to %q, want %s", c.name, now, next, want)
			}
			now = next
		}
		if kept, ok := c.turn("nonsense", now); ok || kept != now {
			t.Errorf("%s accepted unknown word: %q, %v", c.name, kept, ok)
		}
	}
	for word, want := range map[string]string{"wheel": MouseClicks, "buttons": MouseClicks, "scroll": MouseClicks,
		"on": MouseAll, "any": MouseAll, "off": MouseOff} {
		if got, _ := Mouse(word, MouseOff); got != want {
			t.Errorf("/mouse %s sets %s, want %s", word, got, want)
		}
	}
	for word, want := range map[string]string{"on": StatusTop, "top": StatusTop, "bottom": StatusBottom,
		"off": StatusOff} {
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
			t.Errorf("/detail %s returned %q, %v, %v", words, level, session, ok)
		}
	}
}
