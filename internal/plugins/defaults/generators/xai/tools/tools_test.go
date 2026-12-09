package tools

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/generation"
)

// The edit and the extension draw the video card of video_generate, which decodes the whole result, so a read of a transcript with
// previews keeps their results whole
func TestVideoResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 2 {
		t.Fatalf("the plugin declares %d tools, want the edit and the extension", len(defs))
	}
	for _, def := range defs {
		if def.View != generation.VideoTool || !def.Preview.Whole || def.Preview.Long {
			t.Errorf("%s draws %q and previews its results as %+v, want the video card and whole results", def.Name, def.View, def.Preview)
		}
	}
}
