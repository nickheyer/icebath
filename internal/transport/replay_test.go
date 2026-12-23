package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Dedicated test API mode for replay tests.
const replayMode provider.APIMode = "acme-replay"

// replayWire is a test Registrant implementing Replayer and tracking replay counts, caps, and auth keys.
type replayWire struct {
	made    int
	sent    []int
	refuses bool
	// Number of 401 responses to simulate before succeeding, and keys sent per attempt.
	signIns int
	keys    []string
}

func (w *replayWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{replayMode: func(route provider.Route) (provider.Client, error) {
		w.made++
		return &replayClient{wire: w, route: route}, nil
	}}
}

type replayClient struct {
	wire  *replayWire
	route provider.Route
}

func (c *replayClient) Route() provider.Route { return c.route }

func (c *replayClient) Stream(context.Context, *provider.Request, provider.StreamFunc) (*provider.Response, error) {
	return nil, errors.New("a replay was streamed")
}

func (c *replayClient) Bounds(*provider.Sent, int) bool { return !c.wire.refuses }

func (c *replayClient) Replay(_ context.Context, _ *provider.Sent, cap int) (*provider.Response, error) {
	c.wire.sent = append(c.wire.sent, cap)
	c.wire.keys = append(c.wire.keys, c.route.APIKey)
	if c.wire.signIns > 0 {
		c.wire.signIns--
		return nil, &provider.APIError{Provider: "acme", StatusCode: http.StatusUnauthorized, Message: "The key was refused."}
	}
	return &provider.Response{FinishReason: "stop"}, nil
}

// Replay refreshes the credential once on 401 only if the keeper agrees, and does not refresh twice.
func TestARefusedSignInRenewsOnceAndOnlyWhenTheKeeperAgrees(t *testing.T) {
	t.Parallel()
	route := provider.Route{Provider: "acme", Account: "work", Model: "acme/fast-1", BaseURL: "https://api.acme.invalid/v1", Mode: replayMode,
		APIKey: "old"}
	sent := &provider.Sent{Route: route, Mode: replayMode, Body: []byte(`{"model":"acme/fast-1"}`)}
	for _, c := range []struct {
		name    string
		signIns int
		renews  bool
		keys    []string
		asked   int
		refused bool
	}{
		{"keeper renews", 1, true, []string{"old", "fresh"}, 1, false},
		{"keeper declines renewal", 1, false, []string{"old"}, 1, true},
		{"second 401 after renewal", 2, true, []string{"old", "fresh"}, 1, true},
	} {
		wire := &replayWire{signIns: c.signIns}
		r := &Registry{}
		r.Register(wire)
		asked := 0
		live := route
		live.Keeper = &provider.Keeper{Replace: func(context.Context) (string, bool) {
			asked++
			return "fresh", c.renews
		}}
		_, err := r.Replay(context.Background(), nil, live, sent, 16)
		failure, refused := errors.AsType[*provider.APIError](err)
		if refused != c.refused || refused && failure.StatusCode != http.StatusUnauthorized || !refused && err != nil {
			t.Errorf("%s: Replay returned %v", c.name, err)
		}
		if asked != c.asked || !slices.Equal(wire.keys, c.keys) {
			t.Errorf("%s: Replace called %d times with keys %q, want %d and %q", c.name, asked, wire.keys,
				c.asked, c.keys)
		}
	}
}

// Replay rejects routes when account, provider, base URL, or model differs from the recorded attempt,
// as well as unbounded or empty-body requests.
func TestAReplayNeverGoesOutOnAnotherAccountOrModel(t *testing.T) {
	t.Parallel()
	recorded := provider.Route{Provider: "acme", Account: "work", Model: "acme/fast-1", BaseURL: "https://api.acme.invalid/v1", Mode: replayMode}
	sent := &provider.Sent{Route: recorded, Mode: replayMode, Body: []byte(`{"model":"acme/fast-1","messages":[]}`)}
	moved := func(change func(*provider.Route)) provider.Route {
		route := recorded
		change(&route)
		return route
	}
	for _, c := range []struct {
		name  string
		route provider.Route
	}{
		{"different account", moved(func(r *provider.Route) { r.Account = "home" })},
		{"missing account", moved(func(r *provider.Route) { r.Account = "" })},
		{"different model", moved(func(r *provider.Route) { r.Model = "acme/slow-2" })},
		{"different provider", moved(func(r *provider.Route) { r.Provider = "acme-two" })},
		{"different base URL", moved(func(r *provider.Route) { r.BaseURL = "https://eu.acme.invalid/v1" })},
	} {
		wire := &replayWire{}
		r := &Registry{}
		r.Register(wire)
		if _, err := r.Replay(context.Background(), nil, c.route, sent, 16); !errors.Is(err, errMoved) {
			t.Errorf("Replay on %s = %v, want errMoved", c.name, err)
		}
		if wire.made != 0 || len(wire.sent) != 0 {
			t.Errorf("Replay on %s made %d clients and sent %v", c.name, wire.made, wire.sent)
		}
	}

	wire := &replayWire{}
	r := &Registry{}
	r.Register(wire)
	same := moved(func(r *provider.Route) { r.BaseURL += "/" })
	if _, err := r.Replay(context.Background(), nil, same, sent, 0); err != nil || len(wire.sent) != 1 || wire.sent[0] != 1 {
		t.Fatalf("Replay on equivalent route = (%v, %v), want cap raised to 1", err, wire.sent)
	}

	wire = &replayWire{refuses: true}
	r = &Registry{}
	r.Register(wire)
	if _, err := r.Replay(context.Background(), nil, recorded, sent, 16); !errors.Is(err, ErrUnbounded) || len(wire.sent) != 0 {
		t.Fatalf("unbounded Replay = (%v, %v), want ErrUnbounded with no sends", err, wire.sent)
	}
	if _, err := r.Replay(context.Background(), nil, recorded, &provider.Sent{Route: recorded, Mode: replayMode}, 16); !errors.Is(err, ErrUnbounded) {
		t.Fatalf("empty-body Replay = %v, want ErrUnbounded", err)
	}
}

// boundedPayload builds a bounded Chat Completions replay payload using Exact number preservation.
func boundedPayload(t *testing.T, recorded string, cap int, field string) []byte {
	t.Helper()
	var body map[string]any
	if !Exact([]byte(recorded), &body) {
		t.Fatalf("recorded body %s is not a JSON object", recorded)
	}
	BoundedChat(body, cap, field)
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// Resent preserves original bytes, key order, and formatting for unmodified values while patching updated or added fields.
func TestAReplayKeepsEveryUnchangedValueByteForByte(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, recorded string
		field          string
		want           string
	}{
		{
			name:     "update cap in place and drop stream",
			recorded: `{"model":"acme/fast-1","stream":true,"seed":12345678901234567890,"temperature":0.50,"max_tokens":4096,"tools":[{"n":1e3,"ids":[9007199254740993,1.10]}]}`,
			want:     `{"model":"acme/fast-1","seed":12345678901234567890,"temperature":0.50,"max_tokens":16,"tools":[{"n":1e3,"ids":[9007199254740993,1.10]}]}`,
		},
		{
			name:     "preserve internal whitespace in unmodified values",
			recorded: `{"model": "acme/fast-1", "messages": [ {"role": "user", "content": "hi"} ], "max_tokens": 4096}`,
			want:     `{"model":"acme/fast-1","messages":[ {"role": "user", "content": "hi"} ],"max_tokens":16}`,
		},
		{
			name:     "append cap in spec field after recorded keys",
			recorded: `{"z":1,"model":"acme/fast-1","messages":[]}`,
			field:    "max_completion_tokens",
			want:     `{"z":1,"model":"acme/fast-1","messages":[],"max_completion_tokens":16}`,
		},
		{
			name:     "drop cap inside extra_body in place",
			recorded: `{"model":"acme/fast-1","extra_body":{"top_k":5,"max_tokens":99,"thinking":{"type":"x"}},"messages":[]}`,
			want:     `{"model":"acme/fast-1","extra_body":{"top_k":5,"thinking":{"type":"x"}},"messages":[],"max_tokens":16}`,
		},
	} {
		if got := string(Resent([]byte(c.recorded), boundedPayload(t, c.recorded, 16, c.field))); got != c.want {
			t.Errorf("%s: Resent =\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
	unchanged := `{"model": "acme/fast-1",  "max_tokens":16, "messages":[]}`
	var body map[string]any
	if !Exact([]byte(unchanged), &body) {
		t.Fatal("unchanged body is not a JSON object")
	}
	payload, _ := json.Marshal(body)
	if got := string(Resent([]byte(unchanged+"\n"), payload)); got != unchanged {
		t.Fatalf("no-op Resent = %s, want %s", got, unchanged)
	}
}

// BoundedChat updates existing cap fields, falls back to the spec field or max_tokens, and strips nested extra_body caps.
func TestABoundedChatHoldsTheCapInTheFieldTheRequestCapsIn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, recorded, field string
		want                  map[string]any
	}{
		{"max_completion_tokens kept", `{"max_completion_tokens":4096,"max_output_tokens":9}`, "max_tokens",
			map[string]any{"max_completion_tokens": json.Number("16")}},
		{"max_tokens kept", `{"max_tokens":4096,"stream":true,"stream_options":{"include_usage":true}}`, "max_completion_tokens",
			map[string]any{"max_tokens": json.Number("16")}},
		{"both kept", `{"max_tokens":1,"max_completion_tokens":2}`, "",
			map[string]any{"max_tokens": json.Number("16"), "max_completion_tokens": json.Number("16")}},
		{"spec field fallback", `{"max_output_tokens":4096}`, "max_completion_tokens", map[string]any{"max_completion_tokens": json.Number("16")}},
		{"default max_tokens", `{}`, "", map[string]any{"max_tokens": json.Number("16")}},
		{"strip extra_body caps", `{"extra_body":{"max_tokens":1,"max_completion_tokens":2,"max_output_tokens":3,"top_k":5}}`, "",
			map[string]any{"max_tokens": json.Number("16"), "extra_body": map[string]any{"top_k": json.Number("5")}}},
	} {
		var got map[string]any
		if !Exact(boundedPayload(t, c.recorded, 16, c.field), &got) {
			t.Fatalf("%s: payload is not a JSON object", c.name)
		}
		want, _ := json.Marshal(c.want)
		if have, _ := json.Marshal(got); string(have) != string(want) {
			t.Errorf("%s: got %s, want %s", c.name, have, want)
		}
	}
}
