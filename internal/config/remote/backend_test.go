package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
)

// plane stubs the Remote Config HTTP endpoint, tracking applied patches in memory.
type plane struct {
	mu      sync.Mutex
	doc     map[string]any
	version int
	patches []map[string]any
}

func (p *plane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	answer := func() {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"config": p.doc, "profileVersion": p.version, "locks": []any{}})
	}
	switch {
	case r.URL.Path == "/token":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "a-bearer", "expires_in": 3600})
	case r.Method == http.MethodGet:
		answer()
	case r.Method == http.MethodPatch:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.patches = append(p.patches, body)
		sets, _ := body["set"].(map[string]any)
		for key, value := range sets {
			path, err := Decode(key)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			put(p.doc, path, value)
		}
		unsets, _ := body["unset"].([]any)
		for _, key := range unsets {
			path, err := Decode(key.(string))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pop(p.doc, path)
		}
		p.version++
		answer()
	}
}

func TestMoveIsOneChange(t *testing.T) {
	fake := &plane{version: 1, doc: map[string]any{"net": map[string]any{"servers": map[string]any{
		"one": map[string]any{"url": "${NET_URL}", "headers": map[string]any{"Authorization": "${NET_TOKEN}"}},
		"two": map[string]any{"command": "go"},
	}}}}
	server := httptest.NewServer(fake)
	defer server.Close()
	env := map[string]string{URLEnv: server.URL, InstanceEnv: "test", TokenURLEnv: server.URL + "/token", ClientIDEnv: "client",
		ClientSecretEnv: "a-client-secret"}
	backend := New()
	defer backend.Close()
	profile, err := backend.Profile(context.Background(), "default", func(name string) string { return env[name] })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := profile.Move(ctx, "net.servers.one", "net.servers.three"); err != nil {
		t.Fatal(err)
	}
	// Move atomically sets the new key and unsets the old key in a single PATCH request.
	if len(fake.patches) != 1 {
		t.Fatalf("rename sent %d patches, want 1", len(fake.patches))
	}
	patch := fake.patches[0]
	moved := map[string]any{"url": "${NET_URL}", "headers": map[string]any{"Authorization": "${NET_TOKEN}"}}
	if !reflect.DeepEqual(patch["set"], map[string]any{"net.servers.three": moved}) || !reflect.DeepEqual(patch["unset"],
		[]any{"net.servers.one"}) {
		t.Fatalf("rename patch = %v", patch)
	}
	servers, _ := lookup(profile.Doc(), Path{"net", "servers"})
	if !reflect.DeepEqual(servers, map[string]any{"three": moved, "two": map[string]any{"command": "go"}}) {
		t.Fatalf("servers after rename = %v", servers)
	}
	// Conflicting destinations and missing sources are no-ops and send no PATCH requests.
	if err := profile.Move(ctx, "net.servers.three", "net.servers.two"); err == nil {
		t.Fatal("rename succeeded over existing target")
	}
	if err := profile.Move(ctx, "net.servers.none", "net.servers.four"); err != nil {
		t.Fatal(err)
	}
	if len(fake.patches) != 1 {
		t.Fatalf("rejected or no-op rename sent extra patches: %v", fake.patches[1:])
	}
}
