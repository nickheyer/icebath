package httpx

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEventsSanitizesNameAndNormalizesCarriageReturns(t *testing.T) {
	rec := httptest.NewRecorder()
	events := NewEvents(rec)
	if !events.Send("update\r\nevent: injected", "first\rsecond") {
		t.Fatal("Send returned false")
	}
	got := rec.Body.String()
	want := "event: updateevent: injected\ndata: first\ndata: second\n\n"
	if got != want {
		t.Fatalf("SSE frame = %q, want %q", got, want)
	}
	if strings.Count(got, "\n\n") != 1 {
		t.Fatalf("SSE output produced %d events, want 1: %q", strings.Count(got, "\n\n"), got)
	}
}
