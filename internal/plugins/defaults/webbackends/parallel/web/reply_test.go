package web

import (
	"net/http"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// TestRefusalShowsAHead verifies that refusal.page preserves origin HTTP status errors with raw content and sanitizes other failures.
func TestRefusalShowsAHead(t *testing.T) {
	const address = "https://example.test/a"
	for _, c := range []struct {
		name           string
		refusal        refusal
		error, content string
	}{
		{"origin", refusal{URL: required{Text: address}, Status: float64(http.StatusForbidden), ErrorType: required{Text: "http_error"},
			Content: web.Text(words)}, "HTTP 403 from origin", words},
		{"words", refusal{URL: required{Text: address}, ErrorType: required{Text: "fetch_failed"}, Content: web.Text(words)},
			mcp.BodyHead(words), ""},
		{"type", refusal{URL: required{Text: address}, ErrorType: required{Text: web.Text(words)}}, mcp.BodyHead(words), ""},
		{"none", refusal{URL: required{Text: address}, ErrorType: required{Text: " "}, Content: " \n"}, "extraction failed", ""},
	} {
		page := c.refusal.page()
		if page.URL != address || page.Source != address || page.Error != c.error || page.Content != c.content || shown(page.Error) {
			t.Errorf("%s: page = %+v, want error %q", c.name, page, c.error)
		}
	}
}
