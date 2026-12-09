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
// picks a session from wherever it came from. Made when it has none and make says so, otherwise nil. One archived on purpose, as Fresh
// archives it, is no longer its Bot Session: the archive retires its title, so the lookup skips it and a new one is made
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

// The session of the profile that holds the title of a Bot Session, marked. nil when there is none. The store's lookup skips a Bot Session
// archived on purpose, which no longer holds the title, and finds one that only the idle sweep archived, which is still the bot's
func (r *Relay) titled(ctx context.Context, store sessions.Store, name string) (*sessionsv1.Session, error) {
	found, err := store.Titled(ctx, name, sessions.BotChat)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case found.GetProfile() != name || found.GetTitle() != sessions.BotChat:
		return nil, nil
	}
	return r.marked(ctx, store, found)
}

// The session marked as a Bot Session among its own settings, which the teammate rules and the message tool go by, hidden, as one made
// through the HTTP API or by a user comes as neither, and not archived: an archive the idle sweep put on it comes off, as the bot's
// conversation goes on in it
func (r *Relay) marked(ctx context.Context, store sessions.Store, chat *sessionsv1.Session) (*sessionsv1.Session, error) {
	overrides := sessions.OverridesOf(chat)
	set := overrides != nil && overrides.Values[botsconfig.Chat] == true
	if set && chat.GetHidden() && !chat.GetArchived() {
		return chat, nil
	}
	if !set {
		if _, err := store.Configure(ctx, chat.GetId(), map[string]any{botsconfig.Chat: true}, nil, false); err != nil {
			return nil, err
		}
	}
	if !chat.GetHidden() || chat.GetArchived() {
		mark := &sessionsv1.MarkRequest{Id: chat.GetId(), Profile: chat.GetProfile()}
		if !chat.GetHidden() {
			mark.Hidden = proto.Bool(true)
		}
		if chat.GetArchived() {
			mark.Archived = proto.Bool(false)
		}
		if _, err := store.Mark(ctx, mark); err != nil {
			return nil, err
		}
	}
	return store.Get(ctx, chat.GetId())
}

// Puts the Bot Session of the profile aside, so the next message to its bot starts a new one: it stops being marked as a Bot Session and
// is archived on purpose, which retires its title and lists it among the archived sessions as an ordinary conversation. Whether it had one
func (r *Relay) Fresh(ctx context.Context, name string) (bool, error) {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return false, err
	}
	store, err := r.host.Store(r.config.In(name))
	if err != nil {
		return false, err
	}
	// The mark comes off first, so a Bot Session whose archive then fails still holds the title and the next look marks it again
	if _, err := store.Configure(ctx, chat.GetId(), map[string]any{botsconfig.Chat: nil}, nil, false); err != nil {
		return false, err
	}
	_, err = store.Mark(ctx, &sessionsv1.MarkRequest{Id: chat.GetId(), Archived: proto.Bool(true), Profile: name})
	return err == nil, err
}
