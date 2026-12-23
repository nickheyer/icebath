package relay

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Chat returns the Bot Session for the named profile, hidden from normal session lists.
// If make is true and no Bot Session exists yet, a new one is created.
// Deliberately archived sessions lose the Bot Session title, so lookup skips them and creates a new session.
func (r *Relay) Chat(ctx context.Context, name string, make bool) (*sessionsv1.Session, error) {
	if name != profile.Default && !r.config.Exists(name) {
		return nil, fmt.Errorf("Profile %s does not exist. Run /profiles list to see the profiles here.", name)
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
	// Check again in case another process or goroutine created it while waiting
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
		// Another process may have created and claimed the Bot Session title concurrently
		if found, again := r.titled(ctx, store, name); again == nil && found != nil {
			return found, nil
		}
		return nil, fmt.Errorf("Could not create the Bot Session for %s: %s", name, strs.Sentence(err.Error()))
	}
	return r.marked(ctx, store, made)
}

// Finds and normalizes the profile's Bot Session by title, returning nil if none exists.
// Deliberately archived sessions lose the title, whereas auto-archived sessions retain it and are restored.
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

// Ensures the session is marked as a Bot Session, hidden from user session lists, and unarchived.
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

// Fresh archives the profile's current Bot Session and removes its Bot Session mark so the next message starts a new session.
// Returns whether a Bot Session existed.
func (r *Relay) Fresh(ctx context.Context, name string) (bool, error) {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return false, err
	}
	store, err := r.host.Store(r.config.In(name))
	if err != nil {
		return false, err
	}
	// Clear the setting before archiving so a failed archive leaves the title intact for re-marking
	if _, err := store.Configure(ctx, chat.GetId(), map[string]any{botsconfig.Chat: nil}, nil, false); err != nil {
		return false, err
	}
	_, err = store.Mark(ctx, &sessionsv1.MarkRequest{Id: chat.GetId(), Archived: proto.Bool(true), Profile: name})
	return err == nil, err
}
