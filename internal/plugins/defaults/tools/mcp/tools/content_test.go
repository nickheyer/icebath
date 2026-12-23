package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// tagged reports whether text contains any Unicode TAG block characters.
func tagged(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r >= 0xE0000 && r <= 0xE007F })
}

// TestBlocksLoseTags verifies that rendered text, names, and MIME types strip Unicode TAG characters while preserving exact link URIs.
func TestBlocksLoseTags(t *testing.T) {
	x := "\U000E0041"
	embedded := "body" + x
	r := &rendering{server: "srv"}
	text, usable := r.blocks([]*mcp.ContentBlock{
		{Type: "text", Text: "hello" + x},
		{Type: "resource_link", URI: "file:///a" + x + ".txt", Name: "Spec" + x, MimeType: "text/plain" + x},
		{Type: "resource", Resource: &mcp.ResourceContents{URI: "file:///b", Text: &embedded}},
		{Type: "widget" + x, Name: "w" + x},
	}, false)
	want := "hello\n[MCP resource link: uri=file:///a" + x + ".txt, name=Spec, mimeType=text/plain. Fetch it with mcp__srv__read_resource]\n" +
		"body\n[MCP content dropped: unsupported block (type=widget, name=w)]"
	if text != want || usable != 3 {
		t.Fatalf("blocks rendered as %q with %d usable, want %q with 3", text, usable, want)
	}
}

// TestNoticesLoseTags verifies that block notices and undecodable resource labels strip Unicode TAG characters.
func TestNoticesLoseTags(t *testing.T) {
	x := "\U000E0041"
	size := int64(3)
	block := &mcp.ContentBlock{MimeType: "image/x" + x, URI: "u" + x, Name: "n" + x, Size: &size}
	if got, want := details(block, "kind"+x), "type=kind, mimeType=image/x, uri=u"+x+", size=3, name=n"; got != want {
		t.Errorf("details = %q, want %q", got, want)
	}
	bad := "abc"
	r := &rendering{server: "srv"}
	got := r.resource(&mcp.ContentBlock{Type: "resource", Resource: &mcp.ResourceContents{URI: "file:///c", MimeType: "application/pdf" + x, Blob: &bad}})
	if want := "[MCP embedded resource could not be decoded: application/pdf]"; got != want {
		t.Errorf("undecodable resource = %q, want %q", got, want)
	}
}

// TestErrorResultLosesTags verifies that server error results strip Unicode TAG characters from all text blocks.
func TestErrorResultLosesTags(t *testing.T) {
	x := "\U000E0041"
	reason := " because" + x
	r := &rendering{server: "srv"}
	got := r.result(context.Background(), nil, &mcp.CallToolResult{IsError: true, Content: []*mcp.ContentBlock{
		{Type: "text", Text: "failed" + x}, {Type: "resource", Resource: &mcp.ResourceContents{URI: "u", Text: &reason}}}})
	if !strings.Contains(got, "failed because") || tagged(got) {
		t.Errorf("error result = %q", got)
	}
}

// fragments returns any 4-character substrings of value found in text.
func fragments(text, value string) []string {
	var found []string
	for i := 0; i+4 <= len(value); i++ {
		if strings.Contains(text, value[i:i+4]) {
			found = append(found, value[i:i+4])
		}
	}
	return found
}

// TestFloodIsMaskedBeforeItIsCut verifies that secrets are redacted before truncation so no secret fragments leak across the cut boundary.
func TestFloodIsMaskedBeforeItIsCut(t *testing.T) {
	const profile = "mcp-flood"
	secret := "Corr3ct-Horse-Battery-Staple"
	redact.Publish(profile, "mcp-content-test", map[string]string{"DB_PASSWORD": secret}, redact.Least)
	r := &rendering{pool: &pool{profile: profile}, server: "srv"}

	first, last := terminal.HeadTail(resultCap)
	text := strings.Repeat("a", first-10) + secret + strings.Repeat("b", resultCap)
	masked := strings.Repeat("a", first-10) + redact.SourceMark + strings.Repeat("b", resultCap)
	total := utf8.RuneCountInString(masked)
	want := strs.Head(masked, first) + terminal.TruncationNotice(total-resultCap, total, "MCP RESULT", "chars") + strs.Tail(masked, last)
	got := r.truncate(text)
	if found := fragments(got, secret); len(found) > 0 {
		t.Fatalf("truncated result leaked secret fragments %q", found)
	}
	if got != want {
		cut := min(len(got), first+120)
		t.Fatalf("truncated result = %d bytes ending head in %q, want %d bytes ending in %q", len(got), got[first-40:cut], len(want),
			want[first-40:min(len(want), first+120)])
	}

	copies := resultCap/len(secret) + 1
	if got, want := r.truncate(strings.Repeat(secret, copies)), strings.Repeat(redact.SourceMark, copies); got != want {
		t.Fatalf("masked flood length = %d chars, want %d masks", utf8.RuneCountInString(got), copies)
	}

	short := fmt.Sprintf("token %s in a short result", secret)
	if got := r.truncate(short); got != short {
		t.Fatalf("short result became %q", got)
	}
}

// TestStrayCharactersLeaveNamesAndPayloads verifies resource filenames lose control characters and backslashes, and base64 payloads
// lose characters outside the base64 alphabet before decoding.
func TestStrayCharactersLeaveNamesAndPayloads(t *testing.T) {
	for uri, want := range map[string]string{"file:///tmp/a%0Ab.txt": "ab.txt", "file:///tmp/a%5Cb.txt": "ab.txt"} {
		if got := resourceName(uri, ""); got != want {
			t.Errorf("resourceName(%q) = %q, want %q", uri, got, want)
		}
	}
	if raw, notice := (&rendering{}).decode("aGk=\n", "image"); string(raw) != "hi" || notice != "" {
		t.Errorf("decode(aGk=\\n) = %q, %q, want hi with no notice", raw, notice)
	}
}
