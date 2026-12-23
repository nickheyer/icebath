package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	ntfyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/ntfy/config"
)

// fake is a test ntfy server that streams published messages to subscribers.
type fake struct {
	mu        sync.Mutex
	next      int
	streams   map[string][]chan string
	published []*http.Request
	bodies    []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tk_1" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		name := r.URL.Path[1 : len(r.URL.Path)-len("/json")]
		lines := make(chan string, 8)
		f.mu.Lock()
		f.streams[name] = append(f.streams[name], lines)
		f.mu.Unlock()
		fmt.Fprintf(w, `{"id":"o","event":"open","topic":%q}`+"\n", name)
		w.(http.Flusher).Flush()
		for {
			select {
			case line := <-lines:
				io.WriteString(w, line+"\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}
	body, _ := io.ReadAll(r.Body)
	name := r.URL.Path[1:]
	f.mu.Lock()
	f.next++
	id := fmt.Sprintf("m%d", f.next)
	f.published, f.bodies = append(f.published, r), append(f.bodies, string(body))
	line := fmt.Sprintf(`{"id":%q,"time":1700000000,"event":"message","topic":%q,"message":%q}`, id, name, string(body))
	for _, stream := range f.streams[name] {
		stream <- line
	}
	f.mu.Unlock()
	io.WriteString(w, line)
}

func TestNtfy(t *testing.T) {
	api := &fake{streams: map[string][]chan string{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.CloseClientConnections)
	cfg := gatewaytest.Config(t, ntfyconfig.Register, map[string]any{ntfyconfig.Topic: "secret-topic", ntfyconfig.Server: server.URL,
		ntfyconfig.Token: "tk_1"})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	// External publishes arrive as inbound messages.
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/secret-topic", strings.NewReader("what is up"))
	request.Header.Set("Authorization", "Bearer tk_1")
	if _, err := http.DefaultClient.Do(request); err != nil {
		t.Fatal(err)
	}
	got := heard.Next(t)
	if got.Text != "what is up" || got.Chat.ID != "secret-topic" || got.Chat.Kind != gateway.Direct || got.From.ID != "secret-topic" || !got.Mentioned {
		t.Errorf("unexpected inbound message: %+v", got)
	}

	// Outbound replies send Markdown and do not echo back.
	sent, err := conn.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "**all good**", Silent: true})
	if err != nil || sent.ID() == "" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	api.mu.Lock()
	last, body := api.published[len(api.published)-1], api.bodies[len(api.bodies)-1]
	api.mu.Unlock()
	if body != "**all good**" || last.Header.Get("Markdown") != "yes" || last.Header.Get("Priority") != "low" || last.URL.Path != "/secret-topic" {
		t.Errorf("unexpected publish: body=%q headers=%v path=%s", body, last.Header, last.URL.Path)
	}
	request, _ = http.NewRequest(http.MethodPost, server.URL+"/secret-topic", strings.NewReader("second"))
	request.Header.Set("Authorization", "Bearer tk_1")
	http.DefaultClient.Do(request)
	if next := heard.Next(t); next.Text != "second" {
		t.Errorf("got %q after own publish, want %q", next.Text, "second")
	}
}

func TestNtfyRefused(t *testing.T) {
	server := httptest.NewServer(&fake{streams: map[string][]chan string{}})
	defer server.Close()
	cfg := gatewaytest.Config(t, ntfyconfig.Register, map[string]any{ntfyconfig.Topic: "t", ntfyconfig.Server: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil {
		t.Error("expected error reading protected topic without token")
	}
}
