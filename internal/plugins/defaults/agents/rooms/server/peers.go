package server

import (
	"context"
	"strings"

	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

func (s *service) Peers(ctx context.Context, request *roomsv1.PeersRequest) (*roomsv1.PeersResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, shares, reached, err := s.verbs.Peers(ctx, from, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	response := &roomsv1.PeersResponse{ReachedAt: reached}
	for _, peer := range listed {
		response.Peers = append(response.Peers, &roomsv1.Peer{Name: peer.Name, Url: peer.URL, Profile: peer.Profile, Note: peer.Note,
			Keyed: peer.Keyed})
	}
	for _, share := range shares {
		response.Shares = append(response.Shares, toShare(share))
	}
	return response, nil
}

func (s *service) Share(ctx context.Context, request *roomsv1.ShareRequest) (*roomsv1.ShareResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	share, err := s.verbs.Share(ctx, from, request.GetRoom(), request.GetPeer())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.ShareResponse{Share: toShare(share)}, nil
}

func (s *service) Unshare(ctx context.Context, request *roomsv1.UnshareRequest) (*roomsv1.UnshareResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := whose(from.Profile, request.GetRoom()) + "\x00" + strings.ToLower(strings.TrimSpace(request.GetPeer()))
	return s.unshared.Once(ctx, scope, request.GetRequestId(), func() (*roomsv1.UnshareResponse, error) {
		share, err := s.verbs.Unshare(context.WithoutCancel(ctx), from, request.GetRoom(), request.GetPeer())
		if err != nil {
			return nil, failure(err)
		}
		return &roomsv1.UnshareResponse{Share: toShare(share)}, nil
	})
}

func (s *service) ReplicaState(ctx context.Context, request *roomsv1.ReplicaStateRequest) (*roomsv1.ReplicaStateResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, ops, err := s.verbs.ReplicaState(ctx, from, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	said := lang.Of(ctx)
	copied := state.Replica
	response := &roomsv1.ReplicaStateResponse{Room: toRoom(said, state, true), Authority: copied.Room.Authority, Home: copied.Label,
		Url: copied.URL, Known: copied.Known, Kept: copied.Room.Latest, Synced: stamp(copied.Synced), Through: copied.Profile}
	for _, op := range ops {
		response.Queued = append(response.Queued, &roomsv1.Queued{Id: op.ID, Op: op.Op, Queued: stamp(op.Queued), Error: op.Error,
			OpWords: changeWords(said, op.Op)})
	}
	if copied.Work != nil {
		response.Work = toEvidence(said, *copied.Work)
	}
	return response, nil
}

// Promote runs once per request ID, and to its end even when the caller stops waiting: a takeover stopped halfway would leave the
// changes queued for the old host neither replayed here nor queued, so a request sent again reads the first answer instead.
func (s *service) Promote(ctx context.Context, request *roomsv1.PromoteRequest) (*roomsv1.PromoteResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.promoted.Once(ctx, whose(from.Profile, request.GetRoom()), request.GetRequestId(), func() (*roomsv1.PromoteResponse, error) {
		working := context.WithoutCancel(ctx)
		promoted, err := s.verbs.Promote(working, from, request.GetRoom(), request.GetReason())
		if err != nil {
			return nil, failure(err)
		}
		shown, err := s.glanced(working, from, promoted.Room.ID)
		if err != nil {
			return nil, err
		}
		return &roomsv1.PromoteResponse{Room: shown, Previous: promoted.Previous, Epoch: promoted.Room.Epoch,
			Applied: int32(promoted.Applied), Failed: promoted.Failed}, nil
	})
}

func (s *service) Work(ctx context.Context, request *roomsv1.WorkRequest) (*roomsv1.WorkResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	spans, records, err := s.verbs.Work(ctx, from, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	response := &roomsv1.WorkResponse{}
	for _, span := range spans {
		response.Spans = append(response.Spans, &roomsv1.Span{Authority: span.Authority, Epoch: span.Epoch, From: span.From})
	}
	said := lang.Of(ctx)
	for _, record := range records {
		response.Records = append(response.Records, toEvidence(said, record))
	}
	return response, nil
}
