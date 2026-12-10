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
