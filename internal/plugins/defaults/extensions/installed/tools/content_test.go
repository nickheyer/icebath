package tools

import (
	"encoding/json"
	"testing"
)

// TestResultsReachClientsAsContentBlocks verifies how the text an extension tool returns reaches clients as an MCP CallToolResult: a
// CallToolResult whose blocks all name a type is kept as it is, any other JSON value becomes structured content, and anything else
// becomes one text block.
func TestResultsReachClientsAsContentBlocks(t *testing.T) {
	kept := Content(`{"content":[{"type":"text","text":"found 2"},{"type":"image","data":"aGk=","mimeType":"image/png"}],"isError":true}`)
	if len(kept.Content) != 2 || kept.Content[0].Text != "found 2" || kept.Content[1].MimeType != "image/png" || !kept.IsError {
		t.Errorf("typed result = %+v, want the two blocks and the error mark kept", kept)
	}
	untyped := Content(`{"content":[{"text":"no type"}],"count":3}`)
	object, ok := untyped.StructuredContent.(map[string]any)
	if !ok || len(untyped.Content) != 0 || object["count"] == nil {
		t.Errorf("JSON without typed blocks = %+v, want it as structured content", untyped)
	}
	if number := Content("42"); number.StructuredContent == nil || len(number.Content) != 0 {
		t.Errorf("a JSON number = %+v, want it as structured content", number)
	}
	plain := Content("  all done \n")
	if len(plain.Content) != 1 || plain.Content[0].Type != "text" || plain.Content[0].Text != "all done" || plain.StructuredContent != nil {
		t.Errorf("plain text = %+v, want one trimmed text block", plain)
	}
	shown, err := json.Marshal(plain.Shown())
	if err != nil {
		t.Fatal(err)
	}
	if string(shown) != `{"content":[{"type":"text","text":"all done"}]}` {
		t.Errorf("shown plain text = %s", shown)
	}
}
