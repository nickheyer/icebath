package proxy

import (
	"net/http"
	"testing"
)

// [DONE] is owed only after a finished choice or a lastOne mark on a stream that ended cleanly, never after an error, a malformed
// event, an interrupted stream, or a stream that sent its own [DONE].
func TestDoneIsAddedOnlyAfterACleanFinish(t *testing.T) {
	for name, c := range map[string]struct {
		chunks      []string
		interrupted bool
		want        bool
	}{
		"finished choice":         {chunks: []string{`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"}, want: true},
		"split across chunks":     {chunks: []string{`data: {"choices":[{"fin`, `ish_reason":"length"}]}` + "\n", "\n"}, want: true},
		"crlf lines":              {chunks: []string{"data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\r\n\r\n"}, want: true},
		"no closing blank line":   {chunks: []string{`data: {"choices":[{"finish_reason":"stop"}]}`}, want: true},
		"event over two lines":    {chunks: []string{"data: {\"choices\":\ndata: [{\"finish_reason\":\"stop\"}]}\n\n"}, want: true},
		"lastOne true":            {chunks: []string{`data: {"lastOne":true}` + "\n\n"}, want: true},
		"lastOne one":             {chunks: []string{`data: {"lastOne":1}` + "\n\n"}, want: true},
		"lastOne text":            {chunks: []string{`data: {"lastOne":"true"}` + "\n\n"}, want: true},
		"lastOne false":           {chunks: []string{`data: {"lastOne":false}` + "\n\n"}},
		"unfinished choice":       {chunks: []string{`data: {"choices":[{"delta":{"content":"a"},"finish_reason":null}]}` + "\n\n"}},
		"done already sent":       {chunks: []string{`data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n", "data: [DONE]\n\n"}},
		"error event":             {chunks: []string{`data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n", `data: {"error":{"message":"x"}}` + "\n\n"}},
		"error finish reason":     {chunks: []string{`data: {"choices":[{"finish_reason":"provider_error"}]}` + "\n\n"}},
		"malformed event":         {chunks: []string{`data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n", "data: {not json\n\n"}},
		"interrupted stream":      {chunks: []string{`data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n"}, interrupted: true},
		"comment and event lines": {chunks: []string{": keep-alive\nevent: message\n" + `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n"}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			var watch tracker
			for _, chunk := range c.chunks {
				watch.feed([]byte(chunk))
			}
			if c.interrupted {
				watch.interrupt()
			}
			if got := watch.owed(); got != c.want {
				t.Fatalf("owed = %v, want %v", got, c.want)
			}
		})
	}
}

// Only a response announced as an event stream is watched for its end.
func TestOnlyAnEventStreamIsWatched(t *testing.T) {
	for value, want := range map[string]bool{"text/event-stream": true, "Text/Event-Stream; charset=utf-8": true, "application/json": false,
		"": false} {
		header := http.Header{}
		if value != "" {
			header.Set("Content-Type", value)
		}
		if got := streamed(header); got != want {
			t.Fatalf("streamed(%q) = %v, want %v", value, got, want)
		}
	}
}
