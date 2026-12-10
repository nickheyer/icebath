package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// API of the test's own wire, which no other route of the registry speaks
const replayMode provider.APIMode = "acme-replay"

// Wire of the test's own whose clients send recorded attempts again: how many clients it made and the cap of every replay they sent
type replayWire struct {
	made    int
	sent    []int
	refuses bool
	// Replays the provider refuses their sign-in before it answers one, and the key each replay went with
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

// A replay refused its sign-in renews the credential through the route's keeper once and goes out again with the new key only when the
// keeper renews it: a keeper that says no, as one does for a keep-alive its run no longer admits, leaves the refusal as it is and nothing
// goes out again, and a second refusal after a renewal is never renewed again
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
		{"a keeper that renews", 1, true, []string{"old", "fresh"}, 1, false},
		{"a keeper that does not renew", 1, false, []string{"old"}, 1, true},
		{"a second refusal after the renewal", 2, true, []string{"old", "fresh"}, 1, true},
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
			t.Errorf("%s: the replay gives %v", c.name, err)
		}
		if asked != c.asked || !slices.Equal(wire.keys, c.keys) {
			t.Errorf("%s: the keeper was asked %d times and the replays went with the keys %q, want %d and %q", c.name, asked, wire.keys,
				c.asked, c.keys)
		}
	}
}

// A replay goes out only on the account, provider, address, API and model the attempt went to: a live route that moved to another account
// or model at the same address is refused before any client is made or anything sent, as is one the wire can not hold to the cap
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
		{"another account", moved(func(r *provider.Route) { r.Account = "home" })},
		{"no account where one was used", moved(func(r *provider.Route) { r.Account = "" })},
		{"another model", moved(func(r *provider.Route) { r.Model = "acme/slow-2" })},
		{"another provider", moved(func(r *provider.Route) { r.Provider = "acme-two" })},
		{"another address", moved(func(r *provider.Route) { r.BaseURL = "https://eu.acme.invalid/v1" })},
	} {
		wire := &replayWire{}
		r := &Registry{}
		r.Register(wire)
		if _, err := r.Replay(context.Background(), nil, c.route, sent, 16); !errors.Is(err, errMoved) {
			t.Errorf("a replay on %s gives %v, want it refused as moved", c.name, err)
		}
		if wire.made != 0 || len(wire.sent) != 0 {
			t.Errorf("a replay on %s made %d clients and sent %v", c.name, wire.made, wire.sent)
		}
	}

	wire := &replayWire{}
	r := &Registry{}
	r.Register(wire)
	same := moved(func(r *provider.Route) { r.BaseURL += "/" })
	if _, err := r.Replay(context.Background(), nil, same, sent, 0); err != nil || len(wire.sent) != 1 || wire.sent[0] != 1 {
		t.Fatalf("a replay on the same route gives %v and sent %v, want one send with the cap raised to 1", err, wire.sent)
	}

	wire = &replayWire{refuses: true}
	r = &Registry{}
	r.Register(wire)
	if _, err := r.Replay(context.Background(), nil, recorded, sent, 16); !errors.Is(err, ErrUnbounded) || len(wire.sent) != 0 {
		t.Fatalf("a replay the wire can not hold to the cap gives %v and sent %v", err, wire.sent)
	}
	if _, err := r.Replay(context.Background(), nil, recorded, &provider.Sent{Route: recorded, Mode: replayMode}, 16); !errors.Is(err, ErrUnbounded) {
		t.Fatalf("a replay of an attempt with no body gives %v", err)
	}
}

// The payload a wire makes of a recorded body, as each wire makes it: decoded with its numbers kept as written, bounded, and encoded again
func boundedPayload(t *testing.T, recorded string, cap int, field string) []byte {
	t.Helper()
	var body map[string]any
	if !Exact([]byte(recorded), &body) {
		t.Fatalf("the recorded body %s is no JSON object", recorded)
	}
	BoundedChat(body, cap, field)
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// Every value a replay leaves as it was goes out with its recorded bytes in its recorded place: a large integer, a float's spelling, the
// order of the keys and the space inside a kept value; only the fields the replay set, dropped or added differ, an added one last
func TestAReplayKeepsEveryUnchangedValueByteForByte(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, recorded string
		field          string
		want           string
	}{
		{
			name:     "a cap set in place and the stream dropped",
			recorded: `{"model":"acme/fast-1","stream":true,"seed":12345678901234567890,"temperature":0.50,"max_tokens":4096,"tools":[{"n":1e3,"ids":[9007199254740993,1.10]}]}`,
			want:     `{"model":"acme/fast-1","seed":12345678901234567890,"temperature":0.50,"max_tokens":16,"tools":[{"n":1e3,"ids":[9007199254740993,1.10]}]}`,
		},
		{
			name:     "the space inside a kept value",
			recorded: `{"model": "acme/fast-1", "messages": [ {"role": "user", "content": "hi"} ], "max_tokens": 4096}`,
			want:     `{"model":"acme/fast-1","messages":[ {"role": "user", "content": "hi"} ],"max_tokens":16}`,
		},
		{
			name:     "a cap added after the recorded keys in the kind's field",
			recorded: `{"z":1,"model":"acme/fast-1","messages":[]}`,
			field:    "max_completion_tokens",
			want:     `{"z":1,"model":"acme/fast-1","messages":[],"max_completion_tokens":16}`,
		},
		{
			name:     "a cap of an extra body dropped in its place",
			recorded: `{"model":"acme/fast-1","extra_body":{"top_k":5,"max_tokens":99,"thinking":{"type":"x"}},"messages":[]}`,
			want:     `{"model":"acme/fast-1","extra_body":{"top_k":5,"thinking":{"type":"x"}},"messages":[],"max_tokens":16}`,
		},
	} {
		if got := string(Resent([]byte(c.recorded), boundedPayload(t, c.recorded, 16, c.field))); got != c.want {
			t.Errorf("%s: the replay sends\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
	unchanged := `{"model": "acme/fast-1",  "max_tokens":16, "messages":[]}`
	var body map[string]any
	if !Exact([]byte(unchanged), &body) {
		t.Fatal("the body is no JSON object")
	}
	payload, _ := json.Marshal(body)
	if got := string(Resent([]byte(unchanged+"\n"), payload)); got != unchanged {
		t.Fatalf("a replay that changed nothing sends %s, want the recorded body", got)
	}
}

// The cap goes in the field the body caps in, both when it sends both, the kind's field when it sends neither, max_tokens when the kind
// names none, and nothing that could lift it is left at the top or in an extra body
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
		{"the kind's field", `{"max_output_tokens":4096}`, "max_completion_tokens", map[string]any{"max_completion_tokens": json.Number("16")}},
		{"max_tokens for no field", `{}`, "", map[string]any{"max_tokens": json.Number("16")}},
		{"the caps of an extra body dropped", `{"extra_body":{"max_tokens":1,"max_completion_tokens":2,"max_output_tokens":3,"top_k":5}}`, "",
			map[string]any{"max_tokens": json.Number("16"), "extra_body": map[string]any{"top_k": json.Number("5")}}},
	} {
		var got map[string]any
		if !Exact(boundedPayload(t, c.recorded, 16, c.field), &got) {
			t.Fatalf("%s: the payload is no JSON object", c.name)
		}
		want, _ := json.Marshal(c.want)
		if have, _ := json.Marshal(got); string(have) != string(want) {
			t.Errorf("%s: the bounded body is %s, want %s", c.name, have, want)
		}
	}
}
