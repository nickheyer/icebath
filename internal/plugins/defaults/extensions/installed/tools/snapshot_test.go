package tools

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
)

// TestToolDefinitionIsSnapshottedWhateverItDeclares checks that the definition of an extension tool reports that its calls run on
// this machine whether or not the tool marks itself read-only, so checkpoints snapshot for both.
func TestToolDefinitionIsSnapshottedWhateverItDeclares(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		def := Definition(&protocolv1.Tool{Name: "ext_work", ReadOnly: readOnly}, "ext_work")
		if def.Shell == nil {
			t.Errorf("read-only %v: the definition has no Shell, so nothing is snapshotted for its calls", readOnly)
			continue
		}
		if _, folder, runs := def.Shell(nil); !runs || folder != "" {
			t.Errorf("read-only %v: Shell reports runs %v in folder %q, want a run in the session's folder", readOnly, runs, folder)
		}
	}
}

// TestOnlyCodeThatCanWriteFilesIsSnapshotted checks what decides whether an extension's tools are snapshotted: a program always can
// change files, and a module sandboxed inside icebath only when its manifest grants it somewhere to write.
func TestOnlyCodeThatCanWriteFilesIsSnapshotted(t *testing.T) {
	for _, c := range []struct {
		name string
		e    *extensions.Extension
		want bool
	}{
		{"program", &extensions.Extension{Manifest: &extensions.Manifest{Runtime: extensions.Program}}, true},
		{"sandboxed module with no write grant", &extensions.Extension{Manifest: &extensions.Manifest{Runtime: extensions.Wasm}}, false},
		{"sandboxed module granted a folder to write", &extensions.Extension{Manifest: &extensions.Manifest{Runtime: extensions.Wasm,
			Grants: extensions.Grants{Write: []string{"$PROJECT/out"}}}}, true},
		{"no manifest", &extensions.Extension{}, true},
	} {
		if got := writes(c.e); got != c.want {
			t.Errorf("%s: writes = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestToolDefinitionDisplayDefaults checks that extension tool definitions use content-block rendering and default display fallbacks.
func TestToolDefinitionDisplayDefaults(t *testing.T) {
	def := Definition(&protocolv1.Tool{Name: "ext_work"}, "ext_work")
	if def.ViewKind != tools.ViewContentBlocks {
		t.Errorf("ViewKind = %v, want %v", def.ViewKind, tools.ViewContentBlocks)
	}
	if def.View != View {
		t.Errorf("View = %q, want %q", def.View, View)
	}
	if def.Icon != "" {
		t.Errorf("Icon = %q, want empty", def.Icon)
	}
	if got := def.Sign(); got != tools.IconSign("") {
		t.Errorf("Sign() = %q, want %q", got, tools.IconSign(""))
	}
	if got := tools.IconBadge(def.Icon); got != "tool" {
		t.Errorf("IconBadge(%q) = %q, want %q", def.Icon, got, "tool")
	}
	display := def.ProtoDisplay()
	if display.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS {
		t.Errorf("ProtoDisplay().ViewKind = %v, want %v", display.GetViewKind(), toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS)
	}
	if display.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED {
		t.Errorf("ProtoDisplay().Icon = %v, want %v", display.GetIcon(), toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED)
	}
	if display.GetBadge() != "tool" || display.GetEmoji() != tools.IconSign("") {
		t.Errorf("ProtoDisplay() fallback = (%q, %q), want (%q, %q)", display.GetBadge(), display.GetEmoji(), "tool", tools.IconSign(""))
	}
}
