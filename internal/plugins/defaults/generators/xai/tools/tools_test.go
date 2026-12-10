package tools

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/generation"
)

// TestVideoResultsStayWholeInPreviews verifies that edit and extend tools use the video view and preserve full preview output.
func TestVideoResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 2 {
		t.Fatalf("declared %d tools, want 2", len(defs))
	}
	for _, def := range defs {
		if def.View != generation.VideoTool || !def.Preview.Whole || def.Preview.Long {
			t.Errorf("%s has view=%q preview=%+v, want view=%q preview.Whole=true preview.Long=false", def.Name, def.View, def.Preview, generation.VideoTool)
		}
	}
}
