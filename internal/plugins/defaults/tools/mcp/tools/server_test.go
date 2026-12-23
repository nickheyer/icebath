package tools

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
)

// TestRefreshLogsToolNamesSafely verifies that tool-change warnings redact credentials and strip TAG characters from added/removed names.
func TestRefreshLogsToolNamesSafely(t *testing.T) {
	schema := map[string]any{"type": "object"}
	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{mcp.MethodToolsList: map[string]any{"tools": []any{
		map[string]any{"name": "kept", "inputSchema": schema},
		map[string]any{"name": "fresh token=secretvalue" + hiddenOrder, "inputSchema": schema},
	}}}}
	t.Cleanup(func() { close(transport.out) })
	s := newServer(&pool{}, &spec{Name: "srv"})
	s.probe = true
	s.session = mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
	s.tools = []*mcp.Tool{{Name: "kept"}, {Name: "gone token=secretvalue" + hiddenOrder}}
	out := logged(t)
	s.scheduleRefresh()
	s.refresh.Wait()
	fields := record(t, out, "MCP server tools changed")
	added, _ := fields["added"].(string)
	removed, _ := fields["removed"].(string)
	if !strings.HasPrefix(added, "fresh ") || !strings.HasPrefix(removed, "gone ") {
		t.Errorf("logged added=%q removed=%q", added, removed)
	}
	if strings.Contains(added+removed, "secretvalue") || tagged(added+removed) {
		t.Errorf("warning leaked credential or TAG character: added=%q removed=%q", added, removed)
	}
}
