package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

// quietStore is a session store with no sessions, which the chat app tools read.
type quietStore struct {
	sessions.Store
}

func (quietStore) Subscribe() (<-chan []string, func()) {
	changes := make(chan []string)
	return changes, func() { close(changes) }
}

type quietRegistrant struct{}

func (quietRegistrant) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": quietStore{}}
}

// endpointServer hosts an icebath server with the MCP service on a loopback port, for profile "default", which answers MCP clients, and
// profile "quiet", which does not, and returns the service, the server and the address it listens on.
func endpointServer(t *testing.T) (*service, *server.Server, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	t.Setenv(serverconfig.APIKeyVariable, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	manager := mcptools.Register(&tools.Registry{}, &profile.Registry{}, cfg, &mcp.Registry{}, mcptools.Helpers{}, nil)
	t.Cleanup(func() { manager.Close() })
	stores := sessions.New(cfg, nil)
	stores.Register(quietRegistrant{})
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, name := range []string{"default", "quiet"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("default").Set(mcpconfig.ServeEnabled, true); err != nil {
		t.Fatal(err)
	}
	svc := &service{config: cfg, manager: manager, sessions: &stores.Registry, bridges: map[string]*bridge{}}
	srv.Register(svc)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatalf("hosting the test server: %v", err)
	}
	t.Cleanup(func() {
		hosted.Close()
		svc.serving.Close()
		svc.mu.Lock()
		for _, b := range svc.bridges {
			b.stop()
		}
		svc.mu.Unlock()
	})
	return svc, srv, hosted.Address()
}

// keyOf returns the API key of profile, as Endpoint gives it to the profile's owner.
func keyOf(t *testing.T, svc *service, profile string) string {
	t.Helper()
	endpoint, err := svc.Endpoint(t.Context(), &mcpv1.EndpointRequest{Profile: profile})
	if err != nil || endpoint.GetKey() == "" || endpoint.GetKeyVariable() != serverconfig.APIKeyVariable {
		t.Fatalf("Endpoint(%s) = %+v, %v, want the profile's key", profile, endpoint, err)
	}
	return endpoint.GetKey()
}

// call posts msg to the MCP endpoint at url with key, in session when it is set, and returns the status, the session the answer names
// and the answer.
func call(t *testing.T, url, key, session string, msg any) (int, string, *mcp.Message) {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+key)
	if session != "" {
		req.Header.Set(mcp.SessionHeader, session)
		req.Header.Set(mcp.VersionHeader, mcp.HandshakeVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	// A refusal before the endpoint, such as a wrong key, is the HTTP API's error and no JSON-RPC message: it leaves answer empty.
	answer := &mcp.Message{}
	if json.Unmarshal(body, answer) != nil {
		answer = &mcp.Message{}
	}
	return resp.StatusCode, resp.Header.Get(mcp.SessionHeader), answer
}

// rpc builds a JSON-RPC request with id.
func rpc(t *testing.T, id, method string, params any) *mcp.Message {
	t.Helper()
	msg, err := mcp.NewRequest(method, params)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = json.RawMessage(`"` + id + `"`)
	return msg
}

// TestTheEndpointServesMCPToAnotherProgram drives the MCP endpoint on the server's listener with a plain HTTP client, as an MCP client
// in another program does: it starts a session with the profile's API key, lists the chat app tools, calls one, and ends the session.
// A wrong key is refused before any MCP is spoken, and a profile that does not answer MCP clients answers 404 with how to turn it on.
func TestTheEndpointServesMCPToAnotherProgram(t *testing.T) {
	svc, _, address := endpointServer(t)
	key := keyOf(t, svc, "default")
	url := "http://" + address + "/p/default" + Path
	status, session, answer := call(t, url, key, "", rpc(t, "init", mcp.MethodInitialize,
		mcp.InitializeParams{ProtocolVersion: mcp.HandshakeVersion, ClientInfo: mcp.Implementation{Name: "editor"}}))
	var initialized mcp.InitializeResult
	if status != http.StatusOK || session == "" || answer.Error != nil || json.Unmarshal(answer.Result, &initialized) != nil ||
		initialized.ServerInfo.Name != "icebath" || !strings.Contains(initialized.Instructions, "chat app") {
		t.Fatalf("initialize = %d, session %q, %+v", status, session, answer)
	}
	status, _, answer = call(t, url, key, session, rpc(t, "list", mcp.MethodToolsList, nil))
	var listed struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if status != http.StatusOK || json.Unmarshal(answer.Result, &listed) != nil || len(listed.Tools) != len(bridgeTools()) ||
		listed.Tools[0].Name != "conversations_list" {
		t.Errorf("tools/list = %d, %s, want the %d chat app tools", status, answer.Result, len(bridgeTools()))
	}
	status, _, answer = call(t, url, key, session, rpc(t, "call", mcp.MethodToolsCall,
		map[string]any{"name": "events_poll", "arguments": map[string]any{"after_cursor": 0}}))
	var result mcp.CallToolResult
	if status != http.StatusOK || json.Unmarshal(answer.Result, &result) != nil || result.IsError || !strings.Contains(result.Text(), "next_cursor") {
		t.Errorf("tools/call events_poll = %d, %+v", status, answer)
	}
	if n := svc.serving.Count(ownedBy("default")); n != 1 {
		t.Errorf("%d sessions of default open, want 1", n)
	}
	end, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	end.Header.Set("Authorization", "Bearer "+key)
	end.Header.Set(mcp.SessionHeader, session)
	ended, err := http.DefaultClient.Do(end)
	if err != nil {
		t.Fatal(err)
	}
	ended.Body.Close()
	if ended.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE = %d, want 204", ended.StatusCode)
	}
	if status, _, _ := call(t, url, key, session, rpc(t, "late", mcp.MethodPing, nil)); status != http.StatusNotFound {
		t.Errorf("a request of the ended session = %d, want 404", status)
	}

	if status, _, _ := call(t, url, "a-wrong-key-of-enough-length", "", rpc(t, "init", mcp.MethodInitialize, nil)); status !=
		http.StatusUnauthorized {
		t.Errorf("initialize with a wrong key = %d, want 401", status)
	}
	quiet := keyOf(t, svc, "quiet")
	status, _, answer = call(t, "http://"+address+"/p/quiet"+Path, quiet, "", rpc(t, "init", mcp.MethodInitialize, nil))
	if status != http.StatusNotFound || answer.Error == nil || !strings.Contains(answer.Error.Message, mcpconfig.ServeEnabled) {
		t.Errorf("initialize for a profile that does not answer MCP clients = %d, %+v, want 404 naming %s", status, answer,
			mcpconfig.ServeEnabled)
	}
	foreign, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	foreign.Header.Set("Content-Type", "application/json")
	foreign.Header.Set("Authorization", "Bearer "+key)
	foreign.Header.Set("Origin", "https://pages.example")
	refused, err := http.DefaultClient.Do(foreign)
	if err != nil {
		t.Fatal(err)
	}
	refused.Body.Close()
	if refused.StatusCode != http.StatusForbidden {
		t.Errorf("a request from a page's origin not allowed = %d, want 403", refused.StatusCode)
	}
}

// TestServeCarriesASessionOverTheStream verifies McpService.Serve: the first message chooses the profile and carries initialize, the
// answers come back one per message, a tool is called, and the end of the client's stream ends the session.
func TestServeCarriesASessionOverTheStream(t *testing.T) {
	_, srv, _ := endpointServer(t)
	client := mcpv1connect.NewMcpServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	stream, err := client.Serve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	send := func(request *mcpv1.ServeRequest, msg *mcp.Message) *mcp.Message {
		t.Helper()
		data, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		request.Message = string(data)
		if err := stream.Send(request); err != nil {
			t.Fatal(err)
		}
		response, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		answer := &mcp.Message{}
		if err := json.Unmarshal([]byte(response.GetMessage()), answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	initialized := send(&mcpv1.ServeRequest{Profile: "default"}, rpc(t, "1", mcp.MethodInitialize,
		mcp.InitializeParams{ProtocolVersion: mcp.HandshakeVersion}))
	if initialized.Error != nil || !strings.Contains(string(initialized.Result), mcp.HandshakeVersion) {
		t.Fatalf("initialize over Serve = %+v", initialized)
	}
	called := send(&mcpv1.ServeRequest{}, rpc(t, "2", mcp.MethodToolsCall, map[string]any{"name": "permissions_list_open"}))
	var result mcp.CallToolResult
	if called.Error != nil || json.Unmarshal(called.Result, &result) != nil || result.IsError || !strings.Contains(result.Text(), `"count": 0`) {
		t.Errorf("tools/call permissions_list_open over Serve = %+v", called)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("Receive after the client ended its side = %v, want the end of the stream", err)
	}
}

// TestWatchMarksTheEndOfTheOpenPrompts verifies McpService.Watch: a prompt open before the stream began comes first, then a frame with
// listed alone, which tells the client it has every open prompt, then the frames of a prompt opened after.
func TestWatchMarksTheEndOfTheOpenPrompts(t *testing.T) {
	svc, srv, _ := endpointServer(t)
	live := svc.manager.Operations()
	before := connections.New("session-a", "default", "call-a", "connect", []*connections.Target{
		{Name: "alpha", Kind: connections.MCP, Action: "authorize", State: connections.Pending}})
	if err := live.Open(before); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Close(before) })
	client := mcpv1connect.NewMcpServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	stream, err := client.Watch(t.Context(), &mcpv1.WatchRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	next := func() *mcpv1.Operation {
		t.Helper()
		frame, err := stream.Receive()
		if err != nil {
			t.Fatalf("Receive = %v", err)
		}
		return frame
	}
	if open := next(); open.GetId() != before.ID || open.GetListed() || len(open.GetTargets()) != 1 {
		t.Fatalf("first frame = %+v, want the prompt open before the stream", open)
	}
	if mark := next(); !mark.GetListed() || mark.GetId() != "" || len(mark.GetTargets()) != 0 {
		t.Fatalf("second frame = %+v, want the mark with listed alone", mark)
	}
	after := connections.New("session-b", "default", "call-b", "connect", []*connections.Target{
		{Name: "beta", Kind: connections.MCP, Action: "authorize", State: connections.Pending}})
	if err := live.Open(after); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Close(after) })
	waiting := func(target *connections.Target) { target.Detail = "Waiting for the sign-in." }
	if err := after.Refresh("beta", connections.Watcher, waiting); err != nil {
		t.Fatal(err)
	}
	if opened := next(); opened.GetId() != after.ID || opened.GetListed() || opened.GetTargets()[0].GetDetail() != "Waiting for the sign-in." {
		t.Errorf("frame after the mark = %+v, want the prompt opened after it", opened)
	}
}
