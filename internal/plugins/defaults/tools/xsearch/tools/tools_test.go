package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// TestFailedShowsTheHeadOfARefusedAnswer verifies that failed truncates refused response bodies, collapses newlines, and masks credentials.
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
			t.Fatalf("%s: failure is not valid JSON: %v", name, err)
		}
		if out.Success || out.ErrorType != "HTTPError" {
			t.Errorf("%s: got success=%v error_type=%q, want success=false error_type=HTTPError", name, out.Success, out.ErrorType)
		}
		want := mcp.BodyHead((&statusError{response: response}).message())
		if out.Error != want {
			t.Errorf("%s: got error %q, want %q", name, out.Error, want)
		}
		if strings.ContainsAny(out.Error, "\r\n") || strings.Contains(out.Error, "0123456789abcdef0123456789abcdef") {
			t.Errorf("%s: error %q retained a line break or raw credential", name, out.Error)
		}
		if len([]rune(out.Error)) >= len([]rune(long)) {
			t.Errorf("%s: error length %d was not truncated below %d", name, len([]rune(out.Error)), len([]rune(long)))
		}
	}
}

func must(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}
