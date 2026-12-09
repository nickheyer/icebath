package display

import "testing"

// TestEachDetailLevelSetsItsParts checks the presets: the parts of each level spell that level again, minimal hides the tool lines and the
// reasoning, and parts that match none of the levels are custom.
func TestEachDetailLevelSetsItsParts(t *testing.T) {
	for _, level := range Details {
		parts, ok := Preset(level)
		if !ok || Level(parts) != level {
			t.Errorf("the parts of %s spell %s", level, Level(parts))
		}
	}
	if parts, _ := Preset(DetailMinimal); parts.Progress != ProgressOff || parts.Reasoning != FoldHidden || parts.Open {
		t.Errorf("minimal sets %+v", parts)
	}
	if level := Level(Parts{Progress: ProgressNew, Reasoning: FoldOpen}); level != DetailCustom {
		t.Errorf("parts that match none of the levels spell %s, want %s", level, DetailCustom)
	}
}
