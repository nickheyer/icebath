package server

import (
	"context"
	"encoding/json"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// seatsKey is the model-config key storing pinned provider accounts per session.
const seatsKey = sessions.SeatsKey

// seatsOf reads pinned provider accounts from session's model config, or nil.
func seatsOf(session *sessionsv1.Session) map[string]string {
	var recorded struct {
		Seats map[string]string `json:"_seats"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return recorded.Seats
}

// seatsValue normalizes accounts for ModelConfig storage, returning nil to clear empty maps.
func seatsValue(accounts map[string]string) any {
	if len(accounts) == 0 {
		return nil
	}
	return accounts
}

// carriedSeats updates pinned seats across provider or account renames and removals.
func carriedSeats(accounts map[string]string, change provider.Change) (map[string]string, bool) {
	return credentials.CarriedSeats(accounts, change)
}

// seatOf creates a Seat backed by the session store, or read-only when store is nil.
func (a *Agent) seatOf(store sessions.Store, session *sessionsv1.Session, serving func() string) *credentials.Seat {
	if store == nil {
		return credentials.NewSeat(session.GetId(), seatsOf(session), nil)
	}
	return credentials.NewSeat(session.GetId(), seatsOf(session), func(accounts map[string]string) error {
		return store.Update(context.WithoutCancel(a.ctx), serving(), sessions.Change{ModelConfig: map[string]any{seatsKey: seatsValue(accounts)}})
	})
}
