package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Voicing is the agent as voice mode talks to it: it starts sessions, follows the replies they write and takes what the user said.
type Voicing struct {
	Agent *Agent
}

// Voicing returns the agent as voice mode talks to it.
func (a *Agent) Voicing() Voicing {
	return Voicing{Agent: a}
}

// Voices returns nil, since the agent registers no voice of its own.
func (Voicing) Voices(*config.Config) []speech.Voice { return nil }

// Recognizers returns nil, since the agent registers no recognizer of its own.
func (Voicing) Recognizers(*config.Config) []speech.Recognizer { return nil }

// Engines returns nil, since the agent registers no wake-word engine of its own.
func (Voicing) Engines(*config.Config) []speech.Engine { return nil }

// Start creates a session in cfg's profile, in the profile's folder for new sessions, recorded under surface.
func (v Voicing) Start(ctx context.Context, cfg *config.Config, surface string) (string, error) {
	store, err := v.Agent.store()
	if err != nil {
		return "", err
	}
	dir, err := v.Agent.sessions.Folder(cfg)
	if err != nil {
		return "", err
	}
	session, err := store.Create(ctx, &sessionsv1.Session{Profile: cfg.Profile(), Source: surface, Directory: dir})
	if err != nil {
		return "", err
	}
	return session.GetId(), nil
}

// Follow streams the replies session writes, loading the session into this process first.
func (v Voicing) Follow(ctx context.Context, session string) (<-chan speech.Reply, error) {
	events, err := v.Agent.Chats().Follow(ctx, session, true)
	if err != nil || events == nil {
		return nil, err
	}
	out := make(chan speech.Reply, 64)
	go func() {
		defer close(out)
		for e := range events {
			reply := speech.Reply{Delta: e.Delta, Restart: e.Restart, Turn: e.Turn, Unasked: e.Unasked, Busy: e.Busy, Idle: e.Idle,
				Stopped: e.Cut, Continued: e.Continued}
			if e.Message != 0 {
				reply.Message, reply.Interim = e.Text, e.Interim
			}
			select {
			case out <- reply:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Converse sends what the user said to session as a voice message of the client whose identity ctx carries. Words said over the
// session's spoken reply tell the model the reply was cut, and what the user had heard of it.
func (v Voicing) Converse(ctx context.Context, session string, said speech.Utterance) error {
	return v.Agent.wrote(ctx, session, writing{text: said.Text, voice: true, interrupted: said.Interrupted, cutHeard: said.Heard,
		surface: said.Surface, byline: byline{author: tools.AuthorOf(ctx)}})
}
