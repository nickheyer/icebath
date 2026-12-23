package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// unpicked returns the sources the folder and latest steps of Continue leave out: scheduled jobs, subagents and task board workers, whose
// sessions the server runs for other work and a person does not continue.
func unpicked() []string {
	return []string{surface.Cron, surface.Subagent, surface.Kanban}
}

// Continue answers which session a client continues: the session the person named, else the one the client last showed in its place,
// else the newest session of the folder's workspace, else the newest session of the profile. The answer is the newest segment of the
// conversation found. The server keeps nothing for the client, which hands in the session it remembers itself.
func (s *service) Continue(ctx context.Context, request *sessionsv1.ContinueRequest) (*sessionsv1.ContinueResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if named := strings.TrimSpace(request.GetNamed()); named != "" {
		found, err := s.resolved(ctx, store, profile, named)
		if err != nil {
			return nil, err
		}
		if kanban, err := sessions.KanbanOwned(ctx, store, found.GetId()); err != nil {
			return nil, failure(err)
		} else if kanban {
			return nil, connect.NewError(connect.CodeFailedPrecondition, sessions.KanbanRefusal(found.GetId()).Error())
		}
		return s.continued(ctx, store, profile, found, sessionsv1.Continued_CONTINUED_NAMED)
	}
	if last := strings.TrimSpace(request.GetLast()); last != "" {
		// A session deleted since the client showed it, or moved to another profile, leaves the next step to answer.
		found, err := store.Get(ctx, last)
		if err != nil && gone(err) != nil {
			return nil, failure(err)
		}
		if err == nil && found.GetProfile() == profile {
			kanban, err := sessions.KanbanOwned(ctx, store, found.GetId())
			if err != nil {
				return nil, failure(err)
			}
			if !kanban {
				return s.continued(ctx, store, profile, found, sessionsv1.Continued_CONTINUED_LAST)
			}
		}
	}
	steps := []struct {
		workspace string
		from      sessionsv1.Continued
	}{{"", sessionsv1.Continued_CONTINUED_LATEST}}
	if folder := strings.TrimSpace(request.GetFolder()); folder != "" {
		steps = append([]struct {
			workspace string
			from      sessionsv1.Continued
		}{{workspaceOf(ctx, folder), sessionsv1.Continued_CONTINUED_FOLDER}}, steps...)
	}
	for _, step := range steps {
		listed, _, err := store.List(ctx, &sessionsv1.Filter{Profile: profile, Limit: 1, WorkspaceKey: step.workspace,
			ExcludeSources: unpicked()})
		if err != nil {
			return nil, failure(err)
		}
		if len(listed) > 0 {
			return s.continued(ctx, store, profile, listed[0], step.from)
		}
	}
	return &sessionsv1.ContinueResponse{}, nil
}

// continued answers Continue with the newest segment of the conversation found belongs to, flagged as running when a turn runs in it.
func (s *service) continued(ctx context.Context, store sessions.Store, profile string, found *sessionsv1.Session,
	from sessionsv1.Continued) (*sessionsv1.ContinueResponse, error) {
	tip, err := store.Tip(ctx, found.GetId())
	if err != nil {
		return nil, failure(err)
	}
	if tip != "" && tip != found.GetId() {
		if found, err = store.Get(ctx, tip); err != nil {
			return nil, failure(err)
		}
	}
	MarkRunning(ctx, store, profile, found)
	s.markTrees(found)
	return &sessionsv1.ContinueResponse{Session: found, From: from}, nil
}
