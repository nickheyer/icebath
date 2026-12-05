package relay

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The Bot Session of the profile: the session of its own that holds the title, marked as a Bot Session and hidden from the lists a user
// picks a session from wherever it came from. Made when it has none and make says so, otherwise nil. One put aside is no longer its Bot
// Session
func (r *Relay) Chat(ctx context.Context, name string, make bool) (*sessionsv1.Session, error) {
	if name != profile.Default && !r.config.Exists(name) {
		return nil, fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", name)
	}
	cfg := r.config.In(name)
	store, err := r.host.Store(cfg)
	if err != nil {
		return nil, err
	}
	found, err := r.titled(ctx, store, name)
	if err != nil || found != nil || !make {
		return found, err
	}
	r.making.Lock()
	defer r.making.Unlock()
	// Made meanwhile, by this icebath or another
	if found, err := r.titled(ctx, store, name); err != nil || found != nil {
		return found, err
	}
	dir, err := r.stores.Folder(cfg)
	if err != nil {
		return nil, err
	}
	made, err := store.Create(ctx, &sessionsv1.Session{Profile: name, Source: Source, Directory: dir, Title: sessions.BotChat,
		TitleSource: sessions.TitleUser, Hidden: true})
	if err != nil {
		// Another icebath made it as this one tried, and holds the title now
		if found, again := r.titled(ctx, store, name); again == nil && found != nil {
			return found, nil
		}
		return nil, fmt.Errorf("The Bot Session for %s could not be created: %s", name, strs.Sentence(err.Error()))
	}
	return r.marked(ctx, store, made)
}

// The session of the profile that holds the title of a Bot Session and is not put aside, marked. nil when there is none
func (r *Relay) titled(ctx context.Context, store sessions.Store, name string) (*sessionsv1.Session, error) {
	found, err := store.Titled(ctx, name, sessions.BotChat)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case found.GetArchived() || found.GetProfile() != name || found.GetTitle() != sessions.BotChat:
		// Put aside, it gives the title up to the next one made
		return nil, nil
	}
	return r.marked(ctx, store, found)
}

// The session marked as a Bot Session among its own settings, which the teammate rules and the message tool go by, and hidden, as one made
// through the HTTP API or by a user comes as neither
func (r *Relay) marked(ctx context.Context, store sessions.Store, chat *sessionsv1.Session) (*sessionsv1.Session, error) {
	overrides := sessions.OverridesOf(chat)
	if chat.GetHidden() && overrides != nil && overrides.Values[botsconfig.Chat] == true {
		return chat, nil
	}
	if overrides == nil || overrides.Values[botsconfig.Chat] != true {
		if _, err := store.Configure(ctx, chat.GetId(), map[string]any{botsconfig.Chat: true}, nil, false); err != nil {
			return nil, err
		}
	}
	if !chat.GetHidden() {
		hide := &sessionsv1.MarkRequest{Id: chat.GetId(), Hidden: proto.Bool(true), Profile: chat.GetProfile()}
		if _, err := store.Mark(ctx, hide); err != nil {
			return nil, err
		}
	}
	return store.Get(ctx, chat.GetId())
}

// Puts the Bot Session of the profile aside, archived and hidden, so the next message to its bot starts a new one. Whether it had one
func (r *Relay) Fresh(ctx context.Context, name string) (bool, error) {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return false, err
	}
	store, err := r.host.Store(r.config.In(name))
	if err != nil {
		return false, err
	}
	_, err = store.Mark(ctx, &sessionsv1.MarkRequest{Id: chat.GetId(), Archived: proto.Bool(true), Hidden: proto.Bool(true), Profile: name})
	return err == nil, err
}
