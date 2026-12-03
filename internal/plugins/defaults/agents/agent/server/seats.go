package server

import (
	"context"
	"encoding/json"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Key of the model settings of a session holding the accounts it is on, by provider id, which its seat keeps and is made from again
const seatsKey = sessions.SeatsKey

// Accounts the session's record keeps it on, by provider id, as its seat kept them or as it was made on them, such as a subagent on its
// parent's; none for none. The record's account column is the route its last step ran on, which viewers read, and is no seat
func seatsOf(session *sessionsv1.Session) map[string]string {
	var recorded struct {
		Seats map[string]string `json:"_seats"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return recorded.Seats
}

// The accounts as the session's model settings keep them, nil for none, which lets go of the key
func seatsValue(accounts map[string]string) any {
	if len(accounts) == 0 {
		return nil
	}
	return accounts
}

// Accounts carried through a provider or an account renamed or removed, and whether they changed
func carriedSeats(accounts map[string]string, change provider.Change) (map[string]string, bool) {
	return credentials.CarriedSeats(accounts, change)
}

// Seat of the session the record is of, kept on the record of the session the run serves at the time, which a compression moves on to the
// session it continues in; a nil store keeps nothing, for a run made only to read the session by
func (a *Agent) seatOf(store sessions.Store, session *sessionsv1.Session, serving func() string) *credentials.Seat {
	if store == nil {
		return credentials.NewSeat(session.GetId(), seatsOf(session), nil)
	}
	return credentials.NewSeat(session.GetId(), seatsOf(session), func(accounts map[string]string) error {
		return store.Update(context.WithoutCancel(a.ctx), serving(), sessions.Change{ModelConfig: map[string]any{seatsKey: seatsValue(accounts)}})
	})
}
