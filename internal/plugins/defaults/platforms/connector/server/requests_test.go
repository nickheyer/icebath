package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	connectorgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/gateway"
	connectorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/connector/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. effects counts what the requests did.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
	}
}

// TestLinkRequestsSentAgainReachTheConnectorOnce verifies that RequestLink, Unlink and Command sent again with the request ID of an
// earlier request answer as that request did without asking the connector again, and ask it again under another request ID or none.
func TestLinkRequestsSentAgainReachTheConnectorOnce(t *testing.T) {
	var links, unlinks atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/manage/link":
			fmt.Fprintf(w, `{"code":"code-%d","expiresAt":"2030-01-01T00:00:00Z"}`, links.Add(1))
		case "/manage/unlink":
			unlinks.Add(1)
			io.WriteString(w, `{}`)
		default:
			// The connector has no access route, so the connector itself governs linking.
			http.NotFound(w, r)
		}
	}))
	defer relay.Close()
	cfg := gatewaytest.Config(t, connectorconfig.Register, map[string]any{})
	for _, set := range []struct {
		key   string
		value any
	}{{connectorconfig.URL, relay.URL}, {connectorconfig.Platforms, []string{"telegram"}}, {connectorconfig.ID, "agent-1"},
		{connectorconfig.Secret, "secret-1"}, {gatewayconfig.Enabled(connectorconfig.Name), true}} {
		if err := cfg.Set(set.key, set.value); err != nil {
			t.Fatalf("set %s: %v", set.key, err)
		}
	}
	apps := connectorgateway.Register(&gateway.Registry{})
	svc := &service{config: cfg, verbs: &Verbs{config: cfg, apps: apps}}
	ctx := context.Background()
	linked := func() int { return int(links.Load()) }

	sentOnce(t, "RequestLink", func(id string) (*connectorv1.RequestLinkResponse, error) {
		return svc.RequestLink(ctx, &connectorv1.RequestLinkRequest{Platform: "telegram", RequestId: id})
	}, linked)
	sentOnce(t, "Unlink", func(id string) (*connectorv1.UnlinkResponse, error) {
		return svc.Unlink(ctx, &connectorv1.UnlinkRequest{Platform: "telegram", UserId: "user-1", RequestId: id})
	}, func() int { return int(unlinks.Load()) })
	sentOnce(t, "Command", func(id string) (*connectorv1.CommandResponse, error) {
		return svc.Command(ctx, &connectorv1.CommandRequest{Line: "link telegram", RequestId: id})
	}, linked)
}
