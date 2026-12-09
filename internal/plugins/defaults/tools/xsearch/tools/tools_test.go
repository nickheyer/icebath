package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// The failure of a search the service refused shows the head of its answer: on one line, with a credential in it masked, and cut where
// every other refusal body is cut
func TestFailedShowsTheHeadOfARefusedAnswer(t *testing.T) {
	long := "The request was refused.\nAuthorization: Bearer sk-live-0123456789abcdef0123456789abcdef\n" + strings.Repeat("more words ", 80)
	for name, body := range map[string]string{
		"plain text":  long,
		"JSON answer": `{"code": "invalid_request", "error": ` + string(must(json.Marshal(long))) + `}`,
	} {
		response := &web.Response{Status: http.StatusBadRequest, Header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
			Body: []byte(body), URL: "https://api.example.test/v1/responses"}
		var out struct {
			Success   bool   `json:"success"`
			Error     string `json:"error"`
			ErrorType string `json:"error_type"`
		}
		if err := json.Unmarshal([]byte(failed(&statusError{response: response}, time.Second)), &out); err != nil {
			t.Fatalf("%s: the failure is not JSON: %v", name, err)
		}
		if out.Success || out.ErrorType != "HTTPError" {
			t.Errorf("%s: the failure reads success %v and kind %q, want a failed HTTPError", name, out.Success, out.ErrorType)
		}
		want := mcp.BodyHead((&statusError{response: response}).message())
		if out.Error != want {
			t.Errorf("%s: the failure says %q, want the head %q", name, out.Error, want)
		}
		if strings.ContainsAny(out.Error, "\r\n") || strings.Contains(out.Error, "0123456789abcdef0123456789abcdef") {
			t.Errorf("%s: the failure %q keeps a line break or the credential", name, out.Error)
		}
		if len([]rune(out.Error)) >= len([]rune(long)) {
			t.Errorf("%s: the failure has %d characters, want it cut", name, len([]rune(out.Error)))
		}
	}
}

func must(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}
