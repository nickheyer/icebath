package web

import (
	"net/http"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// A page that Parallel could not read gives the page's own status, with the page's body whole as its content, when Parallel names that
// status. Otherwise what Parallel said is the page's error in the form a failed answer gives it: its words, then its error type, and a
// failed extraction when it said neither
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
			t.Errorf("%s: the page came back as %+v, want the error %q", c.name, page, c.error)
		}
	}
}
