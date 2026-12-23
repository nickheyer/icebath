package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prune deletes the ended sessions a filter matches, or lists them on a dry run, skipping the ones a write guard or a live process holds.
// A filter that sets no condition matches the sessions idle longer than the profile's retention unless every is set, so an empty
// request never deletes every session.
func (s *service) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	// A prune sent again matches none of the sessions it deleted, so it gets the first one's answer from the receipt here, and the first
	// one deletes every session it began to delete after its caller went away.
	key := request.GetRequestId()
	return s.pruned.Once(ctx, alike(filter.GetProfile(), request), key, func() (*sessionsv1.PruneResponse, error) {
		return s.prune(lasting(ctx, key), store, filter, request)
	})
}

// prune deletes or lists the sessions filter, request's filter with its profile resolved, matches, as Prune does.
func (s *service) prune(ctx context.Context, store sessions.Store, filter *sessionsv1.Filter,
	request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if request.NeverActiveDays == nil && !request.GetEvery() && !conditioned(filter) {
		cfg, err := s.profileConfig(ctx, filter.GetProfile())
		if err != nil {
			return nil, err
		}
		filter.ActiveBefore = timestamppb.New(time.Now().Add(-time.Duration(keptFor(cfg)) * 24 * time.Hour))
	}
	request = proto.Clone(request).(*sessionsv1.PruneRequest)
	request.Filter = filter
	// Read counts before deleting anything. Unentered-turn pruning selects by age rather than filter, so omit the filter here.
	var counts *sessionsv1.PruneCounts
	var err error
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
	var response *sessionsv1.PruneResponse
	if s.sessions.Guarded() && !request.GetDryRun() {
		response, err = store.PruneGuarded(ctx, request, func(id string) bool {
			if s.guardDelete(ctx, store, id) != nil {
				blocked = append(blocked, id)
				return false
			}
			return true
		})
	} else {
		response, err = store.Prune(ctx, request)
	}
	if response == nil {
		return nil, failure(err)
	}
	response.Counts = counts
	if err == nil && s.sessions.Guarded() && request.GetDryRun() {
		response.Sessions = slices.DeleteFunc(response.GetSessions(), func(session *sessionsv1.Session) bool {
			if s.guardDelete(ctx, store, session.GetId()) != nil {
				blocked = append(blocked, session.GetId())
				return true
			}
			return false
		})
	}
	if len(blocked) > 0 {
		slices.Sort(blocked)
		blocked = slices.Compact(blocked)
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

// errUnnarrowed refuses an archive whose filter has no condition besides its idle cutoff.
const errUnnarrowed = "An archive needs a condition besides its idle cutoff, so it cannot archive every session by accident. Add one, or " +
	"send the request with every set to archive them all."

// Archive archives the sessions a filter matches, or lists them on a dry run, skipping the ones a write guard holds. A filter with no
// condition besides its idle cutoff is refused unless every is set.
func (s *service) Archive(ctx context.Context, request *sessionsv1.ArchiveRequest) (*sessionsv1.ArchiveResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	filter, err := s.scoped(ctx, request.GetFilter())
	if err != nil {
		return nil, err
	}
	if !request.GetEvery() && !narrowed(filter) {
		return nil, invalid(errUnnarrowed)
	}
	if request.GetRequestId() != "" && !request.GetDryRun() {
		// A filter matches no session it archived, so an archive sent again gets the first one's answer from the receipt here, and the
		// first one archives every session it planned after its caller went away.
		return s.archived.Once(ctx, alike(filter.GetProfile(), request), request.GetRequestId(), func() (*sessionsv1.ArchiveResponse, error) {
			return s.archiveReceipted(lasting(ctx, request.GetRequestId()), store, filter, request)
		})
	}
	// Exclude sessions guarded by active windows on this server before previewing or mutating.
	var blocked int32
	if s.sessions.Guarded() || filter.GetIncludeOwned() {
		planned, err := store.Archive(ctx, filter, true)
		if err != nil {
			return nil, failure(err)
		}
		var kept []*sessionsv1.Session
		var ids []string
		for _, session := range planned.GetSessions() {
			if s.guardConversation(ctx, store, session.GetId()) == nil {
				kept = append(kept, session)
				ids = append(ids, session.GetId())
			} else {
				blocked++
			}
		}
		if request.GetDryRun() {
			planned.Sessions = kept
			planned.Owned += blocked
			return planned, nil
		}
		if len(ids) == 0 {
			planned.Sessions = nil
			planned.Owned += blocked
			return planned, nil
		}
		if blocked > 0 {
			filter = proto.Clone(filter).(*sessionsv1.Filter)
			filter.Ids = ids
		}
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
	// Keeping the original ID filter for replay prevents an empty filter from selecting the entire profile.
	targets := slices.DeleteFunc(planned.GetSessions(), func(session *sessionsv1.Session) bool {
		if s.guardConversation(ctx, store, session.GetId()) != nil {
			planned.Owned++
			return true
		}
		return false
	})
	if filter.GetIncludeArchived() && len(filter.GetIds()) > 0 {
		named, err := store.Sessions(ctx, filter.GetIds())
		if err != nil {
			return nil, failure(err)
		}
		seen := map[string]bool{}
		for _, session := range named {
			id := session.GetId()
			if seen[id] {
				continue
			}
			seen[id] = true
			listed := slices.ContainsFunc(targets, func(t *sessionsv1.Session) bool { return t.GetId() == id })
			if !listed && session.GetArchived() && session.GetProfile() == filter.GetProfile() {
				if s.guardConversation(ctx, store, id) == nil {
					targets = append(targets, session)
				} else {
					planned.Owned++
				}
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

// Maintain runs a store maintenance task, streaming its progress lines and ending with a response marked done.
func (s *service) Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, stream sessionsv1connect.SessionServiceMaintainServerStream) error {
	return s.maintain(ctx, request, stream.Send)
}

// maintain runs a store maintenance task for the profile request names, handing each progress line to send and ending with a response
// marked done, which says whether another process holding the store refused the task and whether the task had nothing to do.
func (s *service) maintain(ctx context.Context, request *sessionsv1.MaintainRequest, send func(*sessionsv1.MaintainResponse) error) error {
	if !server.Here(ctx) && (request.GetPath() != "" || request.GetOutput() != "" || request.GetWorkDir() != "" || request.GetReport() != "") {
		return connect.NewError(connect.CodePermissionDenied, "Only a client on the server's computer names files and folders for a store "+
			"task. Leave path, output, work_dir and report empty to work on the session store itself.")
	}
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
			sendErr = send(&sessionsv1.MaintainResponse{Line: line, Tone: tone(said)})
		}
	})
	if sendErr != nil {
		return sendErr
	}
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		return send(&sessionsv1.MaintainResponse{Line: unneeded.Text, Tone: sessionsv1.Tone_TONE_GOOD, Done: true, Unneeded: true})
	}
	if err != nil {
		_, held := errors.AsType[*sessions.HeldError](err)
		return send(&sessionsv1.MaintainResponse{Line: strs.Sentence(rpcerr.Reason(ctx, err)), Done: true, Failed: true, Held: held})
	}
	return send(&sessionsv1.MaintainResponse{Done: true})
}
