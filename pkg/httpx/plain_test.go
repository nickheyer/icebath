package httpx

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestPlainSpeaksHTTP1AloneAndOffersNoALPN(t *testing.T) {
	var mu sync.Mutex
	var proto, alpn string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proto, alpn = r.Proto, r.TLS.NegotiatedProtocol
		mu.Unlock()
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	base := server.Client().Transport.(*http.Transport)
	get := func(transport http.RoundTripper) (string, string) {
		t.Helper()
		response, err := (&http.Client{Transport: transport}).Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		return proto, alpn
	}
	if gotProto, gotALPN := get(base); gotProto != "HTTP/2.0" || gotALPN != "h2" {
		t.Fatalf("base transport protocol = %s (%q), want HTTP/2.0 (h2)", gotProto, gotALPN)
	}
	plain := Plain(base)
	if gotProto, gotALPN := get(plain); gotProto != "HTTP/1.1" || gotALPN != "" {
		t.Errorf("plain transport protocol = %s (%q), want HTTP/1.1 (empty ALPN)", gotProto, gotALPN)
	}
	if Plain(base) != plain || plain.MaxIdleConnsPerHost != 2 {
		t.Errorf("plain transport not shared or MaxIdleConnsPerHost = %d, want 2", plain.MaxIdleConnsPerHost)
	}
	if !base.ForceAttemptHTTP2 || base.MaxIdleConnsPerHost == 2 || len(base.TLSNextProto) == 0 && base.TLSNextProto != nil {
		t.Error("base transport was modified")
	}
}
