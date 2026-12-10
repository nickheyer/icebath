package server

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test prompt text sent in user-turn tests.
const userTurnText = "Say done."

// userTurnWire records request.UserTurn per attempt, failing the first call with a 503 RetryAfter so retries can be verified.
type userTurnWire struct {
	mu    sync.Mutex
	turns []bool
}

func (w *userTurnWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return userTurnClient{wire: w, route: route}, nil
	}}
}

type userTurnClient struct {
	wire  *userTurnWire
	route provider.Route
}

func (c userTurnClient) Route() provider.Route { return c.route }

func (c userTurnClient) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	answer := func(text string) *provider.Response {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}, FinishReason: "stop"}
	}
	last := ""
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_USER {
			last = message.GetText()
		}
	}
	if request.SessionID == "" || !strings.Contains(last, userTurnText) {
		return answer(`{"title": "Done"}`), nil
	}
	w := c.wire
	w.mu.Lock()
	w.turns = append(w.turns, request.UserTurn)
	first := len(w.turns) == 1
	w.mu.Unlock()
	if first {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: request.Model, StatusCode: 503, Kind: provider.ErrServer,
			Message: "The server is busy.", RetryAfter: time.Millisecond}
	}
	return answer("Done."), nil
}

// Only the initial attempt of a user turn sets UserTurn=true (subsequent retries after transient server errors set UserTurn=false).
func TestOnlyTheFirstAttemptOfTheUsersRequestIsTheirTurn(t *testing.T) {
	rig := ledgered(t, false)
	wire := &userTurnWire{}
	rig.a.transports.Register(wire)
	if err := rig.a.wrote(context.Background(), rig.id, writing{text: userTurnText, surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	rig.until(t, "user turn completed", settled(userTurnText, authority.OutcomeCompleted))
	wire.mu.Lock()
	turns := slices.Clone(wire.turns)
	wire.mu.Unlock()
	if !slices.Equal(turns, []bool{true, false}) {
		t.Errorf("got UserTurn sequence %v, want [true false]", turns)
	}
}
