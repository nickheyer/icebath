package toggle

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Verify the frames each busy indicator animates with.
func TestSpinnerFramesFollowTheIndicator(t *testing.T) {
	if frames := Spinner(display.IndicatorEmoji); len(frames) != 16 || frames[0] != frames[1] || frames[1] == frames[2] {
		t.Errorf("emoji frames = %v", frames)
	}
	if frames := Spinner(display.IndicatorASCII); !slices.Equal(frames, []string{"|", "/", "-", `\`}) {
		t.Errorf("ASCII frames = %v", frames)
	}
	if Spinner(display.IndicatorUnicode) != nil {
		t.Error("expected nil frames for Unicode indicator")
	}
}
