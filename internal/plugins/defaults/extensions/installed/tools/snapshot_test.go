package tools

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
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
