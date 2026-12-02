// /refine: a review of the conversation the user asks for, of memory and the skills, with a focus of theirs
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	review "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	memory  *memory.Registry
	reviews *review.Reviews
}

func Register(registry *slash.Registry, host *memory.Registry, reviews *review.Reviews) {
	registry.Register(commands{memory: host, reviews: reviews})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{
		Name:  "refine",
		Usage: "[focus]",
		Help:  "Review this conversation now and save lessons to memory and skills",
		Run:   c.refine,
	}}
}

func (c commands) refine(ctx context.Context, call *slash.Call) (string, error) {
	if call.SessionID == "" {
		return "", errors.New("Nothing to refine yet. Send a message first.")
	}
	if call.Config == nil {
		return "", errors.New("The settings of this session could not be read, so nothing was reviewed.")
	}
	conversation, err := c.memory.Host().Conversation(ctx, call.Config, call.SessionID, sessions.Model)
	if err != nil {
		return "", err
	}
	if len(conversation) == 0 {
		return "", errors.New("Nothing to refine yet. The conversation is empty.")
	}
	scope := review.Both
	if len(memory.StoreOf(call.Config).On()) == 0 {
		scope = review.Skills
	}
	focus := strings.TrimSpace(call.Argument)
	started, err := c.reviews.Start(call.Config, call.SessionID, scope, focus, true)
	switch {
	case err != nil:
		return "", err
	case !started:
		return "A review of this conversation is already running. You are told what it saved when it ends.", nil
	case focus != "":
		return fmt.Sprintf("Reviewing this conversation, focused on “%s”. You are told what it saved when it ends.", focus), nil
	}
	return "Reviewing this conversation. You are told what it saved when it ends.", nil
}
