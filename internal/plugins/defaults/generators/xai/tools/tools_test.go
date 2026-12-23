package tools

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestVideoResultsStayWholeInPreviews verifies that edit and extend tools use the video view kind and preserve full preview output.
func TestVideoResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 2 {
		t.Fatalf("declared %d tools, want 2", len(defs))
	}
	for _, def := range defs {
		if def.ViewKind != tools.ViewMediaVideo || def.View != generation.VideoTool || !def.Preview.Whole || def.Preview.Long {
			t.Errorf("%s has viewKind=%v view=%q preview=%+v, want viewKind=%v view=%q preview.Whole=true preview.Long=false",
				def.Name, def.ViewKind, def.View, def.Preview, tools.ViewMediaVideo, generation.VideoTool)
		}
	}
}
