package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
)

// Converts an internal pending skill write to its RPC representation.
func waitingOf(w skills.Waiting) *skillsv1.Waiting {
	operations, err := json.MarshalIndent(w.Ops, "", "  ")
	if err != nil {
		operations = w.Payload
	}
	var names []string
	for _, name := range strings.Split(w.Target, ",") {
		if name != "" {
			names = append(names, name)
		}
	}
	return &skillsv1.Waiting{Id: w.ID, Action: w.Action, Summary: w.Summary, Origin: w.Origin, Created: timestamppb.New(w.Created()),
		Session: w.Session, Source: w.Source, Reason: w.Reason, Skills: names, Diff: w.Diff, Operations: string(operations),
		Revised: w.RevisedAt > 0}
}

// Maps pending-queue errors to Connect error codes.
func answered(err error) error {
	if errors.Is(err, skills.ErrNotWaiting) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Waiting(ctx context.Context, request *skillsv1.WaitingRequest) (*skillsv1.WaitingResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return nil, answered(err)
	}
	out := &skillsv1.WaitingResponse{Approval: skillsconfig.Approval(scope.Config)}
	for _, w := range writes {
		out.Writes = append(out.Writes, waitingOf(w))
	}
	return out, nil
}

// Answer approves or rejects a queued skill write once per request ID.
func (s *service) Answer(ctx context.Context, request *skillsv1.AnswerRequest) (*skillsv1.AnswerResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.answers.Once(ctx, scoped(scope.Config.Profile(), request.GetId()), id, func() (*skillsv1.AnswerResponse, error) {
		ctx := detached(ctx, id)
		if !request.GetApprove() {
			if err := scope.Refuse(ctx, request.GetId()); err != nil {
				return nil, answered(err)
			}
			return &skillsv1.AnswerResponse{Message: "Rejected. No changes were written."}, nil
		}
		said, err := scope.Allow(ctx, request.GetId())
		if err != nil {
			return nil, answered(err)
		}
		return &skillsv1.AnswerResponse{Message: said}, nil
	})
}

func (s *service) Revise(ctx context.Context, request *skillsv1.ReviseRequest) (*skillsv1.ReviseResponse, error) {
	scope, err := s.scope(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	ops, err := skills.ReadOps(request.GetOperations())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if _, err := scope.Revise(ctx, request.GetId(), ops); err != nil {
		return nil, answered(err)
	}
	writes, err := scope.Waiting(ctx, false)
	if err != nil {
		return nil, answered(err)
	}
	for _, w := range writes {
		if w.ID == request.GetId() {
			return &skillsv1.ReviseResponse{Write: waitingOf(w)}, nil
		}
	}
	return nil, answered(skills.ErrNotWaiting)
}
