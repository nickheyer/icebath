package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// agentAuthor names the agent as the author of a reaction, beside reactionAuthor for the user.
const agentAuthor = "agent"

// reactionTo names what a reaction request targets and sets.
type reactionTo struct {
	// Row ID of the message, or 0 to target the newest message of Newest.
	Message int64
	// Role of the newest message to target when Message is 0.
	Newest sessionsv1.Role
	// Emoji to set, or nil to clear the author's reaction. Setting the emoji the author already set removes it.
	Emoji  *string
	Author string
}

// reactionTarget validates a reaction request. The author defaults to the user, and the target is a row ID or the newest message of
// one role.
func reactionTarget(request *agentv1.ReactRequest) (reactionTo, error) {
	to := reactionTo{Message: request.GetMessageId(), Emoji: request.Emoji, Author: strings.TrimSpace(request.GetAuthor())}
	if to.Message <= 0 {
		switch strings.ToLower(strings.TrimSpace(request.GetNewestRole())) {
		case "user":
			to.Newest = sessionsv1.Role_ROLE_USER
		case "assistant":
			to.Newest = sessionsv1.Role_ROLE_ASSISTANT
		default:
			return to, connect.NewError(connect.CodeInvalidArgument, "Name the message to react to by its ID, or ask for the newest user or "+
				"assistant message.")
		}
	}
	if to.Emoji != nil {
		emoji := strings.TrimSpace(*to.Emoji)
		if emoji == "" {
			return to, connect.NewError(connect.CodeInvalidArgument, "The reaction must be an emoji. Leave it out to clear the reaction.")
		}
		to.Emoji = &emoji
	}
	switch to.Author {
	case "":
		to.Author = reactionAuthor
	case reactionAuthor, agentAuthor:
	default:
		return to, connect.NewError(connect.CodeInvalidArgument, "The reacting author must be user or agent.")
	}
	return to, nil
}

// React sets, replaces, or clears one author's reaction on a message of the session and shows the changed message to watchers. It
// returns the row the reaction landed on with the reactions that row holds afterwards.
func (a *Agent) React(ctx context.Context, id string, to reactionTo) (int64, []*sessionsv1.Reaction, error) {
	store, err := a.store()
	if err != nil {
		return 0, nil, err
	}
	// A compaction moves the live transcript to a continuation, so the newest row is looked up where the agent writes, and the row's
	// lineage check runs from there. A session no run holds is followed to the tip of its compression chain the same way.
	r := a.here(id)
	if r != nil {
		id = r.sessionID()
	} else if tip, err := store.Tip(ctx, id); err == nil && tip != "" {
		id = tip
	}
	message := to.Message
	if message <= 0 {
		if message, err = store.LatestRow(ctx, id, to.Newest, 0, false); err != nil {
			return 0, nil, err
		}
		if message <= 0 {
			return 0, nil, connect.NewError(connect.CodeNotFound, "There is no message to react to yet.")
		}
	}
	// The store removes the author's reaction for an empty emoji and for the emoji the author already set.
	emoji := ""
	if to.Emoji != nil {
		emoji = *to.Emoji
	}
	reactions, found, err := store.React(ctx, id, message, emoji, to.Author)
	if err != nil {
		return 0, nil, err
	}
	if !found {
		return 0, nil, connect.NewError(connect.CodeNotFound, "That message is not in this session.")
	}
	a.reacted(ctx, store, cmp.Or(r, a.here(id)), id, message)
	return message, reactions, nil
}

// reacted shows the message a reaction changed to the watchers of r, the run of session id, or does nothing for nil.
func (a *Agent) reacted(ctx context.Context, store sessions.Store, r *run, id string, message int64) {
	if r == nil {
		return
	}
	shown, err := store.Expand(ctx, id, message, false)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not read the message to show a reaction")
		return
	}
	if shown == nil {
		return
	}
	event := &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(a.config.In(r.profileName()), shown)}}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(event)
}

// React sets, replaces, or clears one author's reaction on a message of the session, once per request ID: setting the emoji the author
// already set removes it, so a reaction sent again with the same request ID must not toggle it back.
func (s *service) React(ctx context.Context, request *agentv1.ReactRequest) (*agentv1.ReactResponse, error) {
	to, err := reactionTarget(request)
	if err != nil {
		return nil, err
	}
	return once(ctx, s.agent, &s.keyed.react, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ReactResponse, error) {
			// A reaction is a write to the session's transcript, so the caller opens the session the way a message does, and a session
			// another client or another icebath holds refuses it.
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			message, reactions, err := s.agent.React(ctx, r.sessionID(), to)
			if err != nil {
				return nil, err
			}
			return &agentv1.ReactResponse{MessageId: message, Reactions: reactions}, nil
		})
}
