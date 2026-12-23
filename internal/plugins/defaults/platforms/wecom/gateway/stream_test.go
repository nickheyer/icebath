package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	wecomconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
)

// TestUnusedBubblesNeverOutliveTheirRequest verifies that a stream Typing opened is dropped, with its idle timer, when its closing
// frame cannot be sent, when its request is evicted, when WeCom drops the subscription, and when the socket closes.
func TestUnusedBubblesNeverOutliveTheirRequest(t *testing.T) {
	cfg := gatewaytest.Config(t, wecomconfig.Register, map[string]any{wecomconfig.BotID: "BOT", wecomconfig.Secret: "SECRET"})
	link, _ := gatewaytest.Link(t, cfg, named(t, wecomconfig.Name))
	b := &bot{link: link, pending: map[string]chan frame{}, requests: map[string]string{}, last: map[string]string{"ada": "REQ1"},
		used: map[string]bool{}, streams: map[string]*stream{}, seeded: map[string]string{}}
	seed := func(request string) *stream {
		one := &stream{request: request, id: request + "-stream", began: time.Now(), timer: time.AfterFunc(time.Hour, func() {})}
		id := growing + request + "|" + one.id
		b.streams[id], b.seeded[request] = one, id
		return one
	}
	gone := func(step string, ones ...*stream) {
		t.Helper()
		if len(b.streams) != 0 || len(b.seeded) != 0 {
			t.Errorf("%s: streams %v and seeded %v remain", step, b.streams, b.seeded)
		}
		for _, one := range ones {
			if one.timer.Stop() {
				t.Errorf("%s: the idle timer of %s was still running", step, one.id)
			}
		}
		clear(b.streams)
		clear(b.seeded)
	}
	// No socket is open, so the closing frame fails without a refusal from WeCom.
	unsent := seed("REQ1")
	b.Finished(context.Background(), gateway.Chat{ID: "ada", Kind: gateway.Direct})
	gone("closing frame unsent", unsent)

	evicted := seed("REQ2")
	b.mu.Lock()
	b.unseed("REQ2")
	b.mu.Unlock()
	gone("request evicted", evicted)

	dropped := seed("REQ3")
	other := &stream{request: "REQ4", id: "other", began: time.Now(), timer: time.AfterFunc(time.Hour, func() {})}
	b.streams[growing+"REQ4|other"] = other
	b.unsubscribed()
	gone("subscription dropped", dropped, other)

	closed := seed("REQ5")
	b.unseedAll()
	gone("socket closed", closed)
}
