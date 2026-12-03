package profile

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The bots as profiles come and go: a renamed profile keeps its messages under its new name, which is its handle from then on, a deleted
// one takes its messages and its loop guard with it, and the teammates of every bot hear of the change from their next message. The
// messages are shared by every profile, so none of this lies in the profile's folder; the Bot Session of a bot is a session of its profile,
// which the session store moves and deletes with it, and its messages being answered stop through the runner host
type registrant struct {
	store *mail.Store
	relay *relay.Relay
}

func Register(registry *profile.Registry, store *mail.Store, messages *relay.Relay) {
	registry.Register(registrant{store: store, relay: messages})
}

// Removes the messages to the profile and its loop guard
func (r registrant) Delete(name string) error {
	defer r.relay.Changed()
	if _, err := r.store.Drop(context.Background(), name); err != nil {
		return &profile.StoreError{Store: "the messages of the bots", Err: err}
	}
	return nil
}

// Gives the new name to the messages to the profile and from it, saying how many it had
func (r registrant) Move(old, renamed string) ([]string, error) {
	defer r.relay.Changed()
	moved, err := r.store.Rekey(context.Background(), old, renamed)
	if err != nil {
		return nil, &profile.StoreError{Store: "the messages of the bots", Err: err}
	}
	if moved == 0 {
		return nil, nil
	}
	return []string{"Moved " + strs.Count(moved, "message") + " of the bots to the new name."}, nil
}

// A profile made from a bot is a bot too, which its teammates hear of from their next message
func (r registrant) Made(profile.Making) ([]string, error) {
	r.relay.Changed()
	return nil, nil
}
