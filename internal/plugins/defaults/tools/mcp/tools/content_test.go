package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// tagged reports whether text has a character in the Unicode TAG block
func tagged(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r >= 0xE0000 && r <= 0xE007F })
}

// TestBlocksLoseTags checks the rendered content against the upstream renderer: text, link names and MIME types, embedded text and
// notices lose their Unicode TAG characters, and a link URI stays exact because the server matches it.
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
		t.Fatalf("the blocks render as %q with %d usable, want %q with 3", text, usable, want)
	}
}

// TestNoticesLoseTags checks the block details in a notice and the label for an embedded resource that could not be decoded.
func TestNoticesLoseTags(t *testing.T) {
	x := "\U000E0041"
	size := int64(3)
	block := &mcp.ContentBlock{MimeType: "image/x" + x, URI: "u" + x, Name: "n" + x, Size: &size}
	if got, want := details(block, "kind"+x), "type=kind, mimeType=image/x, uri=u"+x+", size=3, name=n"; got != want {
		t.Errorf("the details are %q, want %q", got, want)
	}
	bad := "abc"
	r := &rendering{server: "srv"}
	got := r.resource(&mcp.ContentBlock{Type: "resource", Resource: &mcp.ResourceContents{URI: "file:///c", MimeType: "application/pdf" + x, Blob: &bad}})
	if want := "[MCP embedded resource could not be decoded: application/pdf]"; got != want {
		t.Errorf("the undecodable resource renders as %q, want %q", got, want)
	}
}

// TestErrorResultLosesTags checks that an error result from a server loses the Unicode TAG characters in every block text.
func TestErrorResultLosesTags(t *testing.T) {
	x := "\U000E0041"
	reason := " because" + x
	r := &rendering{server: "srv"}
	got := r.result(context.Background(), nil, &mcp.CallToolResult{IsError: true, Content: []*mcp.ContentBlock{
		{Type: "text", Text: "failed" + x}, {Type: "resource", Resource: &mcp.ResourceContents{URI: "u", Text: &reason}}}})
	if !strings.Contains(got, "failed because") || tagged(got) {
		t.Errorf("the error result is %q", got)
	}
}

// Every 4 character piece of the value that the text holds, none when the value left no fragment in it
func fragments(text, value string) []string {
	var found []string
	for i := 0; i+4 <= len(value); i++ {
		if strings.Contains(text, value[i:i+4]) {
			found = append(found, value[i:i+4])
		}
	}
	return found
}

// TestFloodIsMaskedBeforeItIsCut checks a result over the cap against the upstream cut of an MCP result: every value held for the profile
// is masked first, so a value that the head's cut point falls in leaves no fragment on either side, and the masked text is cut to 40
// percent head and 60 percent tail around one notice labelled MCP RESULT. A flood that masking brings within the cap is kept whole, and
// a text within the cap is left as it is for the scrub of the whole result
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
		t.Fatalf("the cut result keeps the pieces %q of the held value", found)
	}
	if got != want {
		cut := min(len(got), first+120)
		t.Fatalf("the cut result is %d bytes ending its head in %q, want %d bytes ending it in %q", len(got), got[first-40:cut], len(want),
			want[first-40:min(len(want), first+120)])
	}

	copies := resultCap/len(secret) + 1
	if got, want := r.truncate(strings.Repeat(secret, copies)), strings.Repeat(redact.SourceMark, copies); got != want {
		t.Fatalf("a flood within the cap once masked is %d characters, want %d whole masks", utf8.RuneCountInString(got), copies)
	}

	short := fmt.Sprintf("token %s in a short result", secret)
	if got := r.truncate(short); got != short {
		t.Fatalf("a result within the cap became %q", got)
	}
}
