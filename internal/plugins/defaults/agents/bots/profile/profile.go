package profile

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// registrant updates shared bot messages and notifies the relay when profiles are created, renamed, or deleted.
type registrant struct {
	store *mail.Store
	relay *relay.Relay
}

func Register(registry *profile.Registry, store *mail.Store, messages *relay.Relay) {
	registry.Register(registrant{store: store, relay: messages})
}

// Delete removes deliveries and loop guard state for the deleted profile.
func (r registrant) Delete(name string) error {
	defer r.relay.Changed()
	if _, err := r.store.Drop(context.Background(), name); err != nil {
		return &profile.StoreError{Store: "the bot messages", Err: err}
	}
	return nil
}

// Move rekeys bot messages from old to renamed.
func (r registrant) Move(old, renamed string) ([]string, error) {
	defer r.relay.Changed()
	moved, err := r.store.Rekey(context.Background(), old, renamed)
	if err != nil {
		return nil, &profile.StoreError{Store: "the bot messages", Err: err}
	}
	if moved == 0 {
		return nil, nil
	}
	return []string{"Moved " + strs.Count(moved, "bot message") + " to the new profile name."}, nil
}

// Made notifies the relay so teammate prompts refresh when a new profile is created.
func (r registrant) Made(profile.Making) ([]string, error) {
	r.relay.Changed()
	return nil, nil
}

// Holds reports active local or peer bot message work for name so idle sleep and profile moves wait until it finishes.
func (r registrant) Holds(name string) string {
	if r.relay == nil {
		return ""
	}
	return r.relay.Holds(name)
}
