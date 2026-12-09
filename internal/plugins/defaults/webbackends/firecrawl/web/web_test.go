package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/mcp"
)

// A page whose own answer failed carries Firecrawl's words for why in its error the way every other failure reads: on one line, cut to
// 300 characters and with every credential and hidden character masked. The page's body stays its content
func TestPageFailureShowsAHead(t *testing.T) {
	words := refusedBody("Bearer fc-synthetic0123456789")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"markdown": "Forbidden here",
			"metadata": map[string]any{"statusCode": http.StatusForbidden, "error": words, "url": "http://" + r.Host + "/page", "title": "Denied"}}})
	}))
	t.Cleanup(server.Close)
	cfg := settings(t, true, nil)
	page := client{cfg: cfg, base: server.URL}.read(context.Background(), cfg, server.URL+"/page", []string{"markdown"}, "markdown")
	want := "HTTP 403 from origin: " + strings.TrimSpace(mcp.BodyHead(words))
	if page.Error != want || page.Content != "Forbidden here" || page.Title != "Denied" {
		t.Errorf("the page came back as %+v, want the error %q", page, want)
	}
	if strings.Contains(page.Error, "secretvalue") || strings.Contains(page.Error, "synthetic0123456789") || hidden(page.Error) {
		t.Errorf("the page error shows a credential or a hidden character: %q", page.Error)
	}
}
