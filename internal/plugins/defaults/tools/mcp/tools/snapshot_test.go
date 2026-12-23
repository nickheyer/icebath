package tools

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
)

// TestLocalServerToolIsSnapshottedWhateverItDeclares builds the definitions of a tool that marks itself read-only and of one that
// does not, for a server started on this machine and for a remote one, and checks that every tool of the local server reports that
// its calls run here, so checkpoints snapshot for them, and that no tool of the remote server does.
func TestLocalServerToolIsSnapshottedWhateverItDeclares(t *testing.T) {
	readOnly := true
	for _, c := range []struct {
		name  string
		spec  *spec
		tool  *mcp.Tool
		local bool
	}{
		{"local, declared read-only", &spec{Name: "local", Timeout: time.Minute},
			&mcp.Tool{Name: "peek", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: &readOnly}}, true},
		{"local, undeclared", &spec{Name: "local", Timeout: time.Minute}, &mcp.Tool{Name: "work"}, true},
		{"remote, declared read-only", &spec{Name: "far", URL: "https://mcp.example.test/mcp", Timeout: time.Minute},
			&mcp.Tool{Name: "peek", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: &readOnly}}, false},
		{"remote, undeclared", &spec{Name: "far", URL: "https://mcp.example.test/mcp", Timeout: time.Minute}, &mcp.Tool{Name: "work"}, false},
	} {
		def := (&pool{}).toolDef(&server{name: c.spec.Name}, c.spec, c.tool)
		if (def.Shell != nil) != c.local {
			t.Errorf("%s: Shell set = %v, want %v", c.name, def.Shell != nil, c.local)
			continue
		}
		if def.Shell == nil {
			continue
		}
		if _, folder, runs := def.Shell(nil); !runs || folder != "" {
			t.Errorf("%s: Shell reports runs %v in folder %q, want a run in the session's folder", c.name, runs, folder)
		}
	}
}
