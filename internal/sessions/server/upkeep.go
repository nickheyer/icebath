package server

import (
	"context"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func (s *service) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.PruneRequest)
	request.Filter = filter
	// Read counts before deleting anything. Unentered-turn pruning selects by age rather than filter, so omit the filter here.
	var counts *sessionsv1.PruneCounts
	if request.NeverActiveDays == nil {
		if counts, err = store.CountPrune(ctx, filter); err != nil {
			return nil, failure(err)
		}
	}
	if request.GetEstimate() {
		estimate, err := store.Estimate(ctx, request, request.GetWhole())
		if err != nil {
			return nil, failure(err)
		}
		return &sessionsv1.PruneResponse{Estimate: estimate, Counts: counts}, nil
	}
	var blocked []string
	if s.sessions.Guarded() && !request.GetDryRun() {
		preview := proto.Clone(request).(*sessionsv1.PruneRequest)
		preview.DryRun = true
		planned, err := store.Prune(ctx, preview)
		if err != nil {
			return nil, failure(err)
		}
		var allowed []string
		for _, session := range planned.GetSessions() {
			if s.guardDelete(ctx, store, session.GetId()) == nil {
				allowed = append(allowed, session.GetId())
			} else {
				blocked = append(blocked, session.GetId())
			}
		}
		if len(blocked) > 0 {
			slices.Sort(blocked)
			blocked = slices.Compact(blocked)
			if len(allowed) == 0 {
				return &sessionsv1.PruneResponse{Counts: counts, Owned: planned.GetOwned() + int32(len(blocked)),
					Pinned: planned.GetPinned(), Skipped: blocked}, nil
			}
			narrow := proto.Clone(filter).(*sessionsv1.Filter)
			narrow.Ids = allowed
			if request.NeverActiveDays != nil {
				narrow.IncludeArchived, narrow.IncludeHidden, narrow.IncludeEmpty, narrow.IncludeChildren = true, true, true, true
				request.NeverActiveDays = nil
			}
			request.Filter = narrow
		}
	}
	response, err := store.Prune(ctx, request)
	if response == nil {
		return nil, failure(err)
	}
	response.Counts = counts
	if len(blocked) > 0 {
		response.Owned += int32(len(blocked))
		skipped := append(slices.Clone(response.GetSkipped()), blocked...)
		slices.Sort(skipped)
		response.Skipped = slices.Compact(skipped)
	}
	// Release every deleted session (listed heads and any dependent rows), even if a later delete fails partway through.
	if !request.GetDryRun() {
		gone := slices.Clone(response.GetDeletedIds())
		for _, session := range response.GetSessions() {
			gone = append(gone, session.GetId())
		}
		slices.Sort(gone)
		for _, id := range slices.Compact(gone) {
			s.sessions.Release(ctx, id)
		}
	}
	return response, failure(err)
}

func (s *service) Archive(ctx context.Context, request *sessionsv1.ArchiveRequest) (*sessionsv1.ArchiveResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	// Exclude sessions guarded by active windows on this server before mutating.
	var blocked int32
	if (s.sessions.Guarded() || filter.GetIncludeOwned()) && !request.GetDryRun() {
		planned, err := store.Archive(ctx, filter, true)
		if err != nil {
			return nil, failure(err)
		}
		var ids []string
		for _, session := range planned.GetSessions() {
			if s.guardConversation(ctx, store, session.GetId()) == nil {
				ids = append(ids, session.GetId())
			} else {
				blocked++
			}
		}
		replaying := request.GetRequestId() != "" && filter.GetIncludeArchived() && len(filter.GetIds()) > 0
		if len(ids) == 0 && !replaying {
			planned.Sessions = nil
			planned.Owned += blocked
			return planned, nil
		}
		if blocked > 0 {
			filter = proto.Clone(filter).(*sessionsv1.Filter)
			filter.Ids = ids
		}
	}
	if request.GetRequestId() != "" && !request.GetDryRun() {
		response, err := s.archiveReceipted(ctx, store, filter, request)
		if response != nil {
			response.Owned += blocked
		}
		return response, err
	}
	response, err := store.Archive(ctx, filter, request.GetDryRun())
	if response != nil {
		response.Owned += blocked
	}
	return response, failure(err)
}

// archiveReceipted archives each matching session via a separate receipted mutation under the request ID so duplicate requests do not
// re-apply. With include_archived set, explicitly named archived writable sessions are replayed from their receipts. Expected revision or
// generation fences are rejected when the filter matches multiple sessions.
func (s *service) archiveReceipted(ctx context.Context, store sessions.Store, filter *sessionsv1.Filter,
	request *sessionsv1.ArchiveRequest) (*sessionsv1.ArchiveResponse, error) {
	planned, err := store.Archive(ctx, filter, true)
	if err != nil {
		return nil, failure(err)
	}
	targets := planned.GetSessions()
	if filter.GetIncludeArchived() && len(filter.GetIds()) > 0 {
		named, err := store.Sessions(ctx, filter.GetIds())
		if err != nil {
			return nil, failure(err)
		}
		for _, session := range named {
			listed := slices.ContainsFunc(targets, func(t *sessionsv1.Session) bool { return t.GetId() == session.GetId() })
			if !listed && session.GetArchived() && session.GetProfile() == filter.GetProfile() && s.guardConversation(ctx, store, session.GetId()) == nil {
				targets = append(targets, session)
			}
		}
	}
	if (request.ExpectedRevision != nil || request.ExpectedGeneration != nil) && len(targets) > 1 {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "expected_revision",
			"Expected revision and generation apply to one session, but the filter matches multiple."))
	}
	out := &sessionsv1.ArchiveResponse{Owned: planned.GetOwned(), Pinned: planned.GetPinned()}
	writer := s.writer()
	for _, session := range targets {
		if _, err := writer.mutate(ctx, store, session, request.GetRequestId(), request.ExpectedRevision, request.ExpectedGeneration,
			authority.Archive{Archived: true}); err != nil {
			return nil, err
		}
		out.Sessions = append(out.Sessions, session)
		out.Archived++
	}
	return out, nil
}

func (s *service) Stats(ctx context.Context, request *sessionsv1.StatsRequest) (*sessionsv1.StatsResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	response, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return nil, failure(err)
	}
	response.Profile, response.Exports = cfg.Profile(), export.Exports(cfg.ProfileDir(cfg.Profile()))
	caps, health := store.Capabilities(), store.Health()
	response.Capabilities = &sessionsv1.Capabilities{
		FullText:     caps.FullText,
		Substring:    caps.Substring,
		Claims:       caps.Claims,
		CrossProcess: caps.CrossProcess,
		Remote:       caps.Remote,
		Reopen:       caps.Reopen,
		Fences:       caps.Fences,
		Admissions:   caps.Admissions,
		Receipts:     caps.Receipts,
		Admin:        caps.Admin,
	}
	// Run the probe before reading state so any detected structural damage latches into the state first.
	probe := health.Probe(ctx)
	response.Health = &sessionsv1.Probe{Status: string(probe.Status), Detail: probe.Detail, State: string(health.State())}
	return response, nil
}

func (s *service) Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, stream sessionsv1connect.SessionServiceMaintainServerStream) error {
	store, err := s.store()
	if err != nil {
		return err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	request = proto.Clone(request).(*sessionsv1.MaintainRequest)
	request.Profile = profile
	var sendErr error
	err = store.Maintain(ctx, request, func(line string, said sessions.Tone) {
		if sendErr == nil {
			sendErr = stream.Send(&sessionsv1.MaintainResponse{Line: line, Tone: tone(said)})
		}
	})
	if sendErr != nil {
		return sendErr
	}
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		return stream.Send(&sessionsv1.MaintainResponse{Line: unneeded.Text, Tone: sessionsv1.Tone_TONE_GOOD, Done: true, Unneeded: true})
	}
	if err != nil {
		_, held := errors.AsType[*sessions.HeldError](err)
		return stream.Send(&sessionsv1.MaintainResponse{Line: strs.Sentence(rpcerr.Reason(ctx, err)), Done: true, Failed: true, Held: held})
	}
	return stream.Send(&sessionsv1.MaintainResponse{Done: true})
}
