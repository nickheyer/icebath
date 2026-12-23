package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
)

func (s *service) Search(ctx context.Context, request *sessionsv1.SearchRequest) (*sessionsv1.SearchResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	request = proto.Clone(request).(*sessionsv1.SearchRequest)
	request.Profile = profile
	// Resolve scoped session IDs matching filter references; unresolved references stay unchanged so they match nothing.
	if request.GetCompactedIn() != "" {
		if request.CompactedIn, err = scopedID(ctx, store, profile, request.GetCompactedIn()); err != nil {
			return nil, err
		}
	}
	for i, ref := range request.GetSessions().GetIds() {
		if request.Sessions.Ids[i], err = scopedID(ctx, store, profile, ref); err != nil {
			return nil, err
		}
	}
	hits, err := store.Search(ctx, request)
	if err != nil {
		return nil, failure(err)
	}
	s.attributed(ctx, store, profile, hits)
	return &sessionsv1.SearchResponse{Hits: hits, Profile: profile}, nil
}

// attributed fills who runs the session of each hit and the title of the tool whose result a hit is in, reading the sessions in one
// store read. A session that cannot be read leaves its hits without an owner, which a client takes as nobody running it.
func (s *service) attributed(ctx context.Context, store sessions.Store, profile string, hits []*sessionsv1.Hit) {
	if len(hits) == 0 {
		return
	}
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.GetSessionId())
	}
	owners := map[string]*sessionsv1.Owner{}
	if listed, err := store.Sessions(ctx, ids); err == nil {
		for _, session := range listed {
			if session.GetProfile() == profile && session.GetOwner().GetProcess() != "" {
				owners[session.GetId()] = session.GetOwner()
			}
		}
	}
	said := lang.Of(ctx)
	for _, hit := range hits {
		hit.Owner = owners[hit.GetSessionId()]
		if name := hit.GetToolName(); name != "" && s.tools != nil {
			if def, ok := s.tools.Def(name); ok {
				hit.ToolTitle = said.Copy("tool:"+def.Name+":title", def.Label())
			}
		}
	}
}

// scopedID resolves ref within profile to a session ID, returning ref unchanged if not found.
func scopedID(ctx context.Context, store sessions.Store, profile, ref string) (string, error) {
	session, err := store.Resolve(ctx, profile, ref)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return ref, nil
	case err != nil:
		return "", failure(err)
	}
	return session.GetId(), nil
}

func (s *service) Prompts(ctx context.Context, request *sessionsv1.PromptsRequest) (*sessionsv1.PromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	if _, err := s.own(ctx, store, request.GetProfile(), request.GetId()); err != nil {
		return nil, err
	}
	prompts, err := store.Prompts(ctx, request.GetId(), cmp.Or(int(request.GetLimit()), 50))
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.PromptsResponse{Prompts: prompts}, nil
}

func (s *service) RefreshPrompts(ctx context.Context, request *sessionsv1.RefreshPromptsRequest) (*sessionsv1.RefreshPromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.refreshed.Once(ctx, alike(cfg.Profile(), request), key, func() (*sessionsv1.RefreshPromptsResponse, error) {
		return s.refreshPrompts(lasting(ctx, key), store, cfg, request)
	})
}

// refreshPrompts marks the session request names, or every session of cfg's profile, to rebuild its system prompt, as RefreshPrompts
// does.
func (s *service) refreshPrompts(ctx context.Context, store sessions.Store, cfg *config.Config,
	request *sessionsv1.RefreshPromptsRequest) (*sessionsv1.RefreshPromptsResponse, error) {
	profile := cfg.Profile()
	id := request.GetSessionId()
	if id == "" {
		// The profile epoch is profile state rather than a write to any session, so sessions another window, another process or the
		// server runs are marked too, and each picks up the bumped epoch on its next turn without a keeper refresh.
		held, epoch, err := store.RefreshProfile(ctx, profile)
		if err != nil {
			return nil, failure(err)
		}
		return &sessionsv1.RefreshPromptsResponse{Sessions: held, Epoch: epoch}, nil
	}
	session, err := s.resolved(ctx, store, profile, id)
	if err != nil {
		return nil, err
	}
	id = session.GetId()
	if err := s.guardConversation(ctx, store, id); err != nil {
		return nil, err
	}
	held, epoch, err := store.RefreshPrompts(ctx, id)
	if err != nil {
		return nil, failure(err)
	}
	if err := s.prompts.Refresh(ctx, cfg, id); err != nil && !errors.Is(err, prompt.ErrNoKeeper) {
		return nil, failure(err)
	}
	return &sessionsv1.RefreshPromptsResponse{SessionId: id, Sessions: held, Epoch: epoch}, nil
}

func (s *service) RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest) (*sessionsv1.RepairPromptsResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.repaired.Once(ctx, alike(cfg.Profile(), request), key, func() (*sessionsv1.RepairPromptsResponse, error) {
		return s.repairPrompts(lasting(ctx, key), store, cfg, request)
	})
}

// repairPrompts checks, and with apply clears, the damaged stored prompts of the session request names or of cfg's profile, as
// RepairPrompts does.
func (s *service) repairPrompts(ctx context.Context, store sessions.Store, cfg *config.Config,
	request *sessionsv1.RepairPromptsRequest) (*sessionsv1.RepairPromptsResponse, error) {
	profile := cfg.Profile()
	request = proto.Clone(request).(*sessionsv1.RepairPromptsRequest)
	request.Profile = profile
	// Sessions with the same tool set expect the same guidance, so each tool set's prompt sections are built once per request.
	guided := map[string][]string{}
	expected := func(tools []string) []string {
		key := strings.Join(tools, "\x00")
		if found, ok := guided[key]; ok {
			return found
		}
		guided[key] = s.guidance(ctx, cfg, tools)
		return guided[key]
	}
	id := request.GetSessionId()
	if id == "" && request.GetApply() {
		return s.repairProfile(ctx, store, cfg, request, expected)
	}
	if id != "" {
		session, err := s.resolved(ctx, store, profile, id)
		if err != nil {
			return nil, err
		}
		request.SessionId = session.GetId()
		if request.GetApply() {
			if err := s.guardConversation(ctx, store, request.GetSessionId()); err != nil {
				return nil, err
			}
		}
	}
	response, err := store.RepairPrompts(ctx, request, expected)
	if err != nil {
		return nil, failure(err)
	}
	if held := response.GetHeld(); len(held) > 0 {
		// A named session that another live process runs is refused the way the write guards refuse one this server runs.
		return nil, connect.NewError(connect.CodeFailedPrecondition, held[0].GetReason())
	}
	if err := s.rebuilt(ctx, cfg, response.GetCleared()); err != nil {
		return nil, err
	}
	return response, nil
}

// repairProfile checks every stored prompt in the request's profile, then clears each damaged prompt permitted
// by write guards one session at a time. Sessions actively run by another window, the server, or another live
// process keep their prompts and are reported in Held with the refusal reason, while Findings and Unverifiable
// report the initial scan results.
func (s *service) repairProfile(ctx context.Context, store sessions.Store, cfg *config.Config, request *sessionsv1.RepairPromptsRequest,
	expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error) {
	check := proto.Clone(request).(*sessionsv1.RepairPromptsRequest)
	check.Apply = false
	found, err := store.RepairPrompts(ctx, check, expected)
	if err != nil {
		return nil, failure(err)
	}
	out := &sessionsv1.RepairPromptsResponse{Findings: found.GetFindings(), Unverifiable: found.GetUnverifiable()}
	for _, finding := range found.GetFindings() {
		if err := s.guardConversation(ctx, store, finding.GetId()); err != nil {
			out.Held = append(out.Held, &sessionsv1.PromptFinding{Id: finding.GetId(), PromptChars: finding.GetPromptChars(),
				Reason: rpcerr.Reason(ctx, err)})
			continue
		}
		applied, err := store.RepairPrompts(ctx, &sessionsv1.RepairPromptsRequest{SessionId: finding.GetId(), Apply: true,
			Profile: request.GetProfile()}, expected)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			// The session was deleted after the check, so nothing is left to repair.
			continue
		case err != nil:
			return nil, failure(err)
		}
		out.Cleared = append(out.Cleared, applied.GetCleared()...)
		out.Held = append(out.Held, applied.GetHeld()...)
	}
	if err := s.rebuilt(ctx, cfg, out.GetCleared()); err != nil {
		return nil, err
	}
	return out, nil
}

// rebuilt evicts the cached in-memory system prompt for each cleared session running in this process
// so its next turn builds and saves a fresh prompt instead of reusing the damaged prompt.
func (s *service) rebuilt(ctx context.Context, cfg *config.Config, cleared []string) error {
	for _, id := range cleared {
		err := s.prompts.Refresh(ctx, cfg, id)
		// A session deleted since it was cleared has no prompt left to drop.
		gone := errors.Is(err, sessions.ErrNotFound) || connect.CodeOf(err) == connect.CodeNotFound
		if err != nil && !errors.Is(err, prompt.ErrNoKeeper) && !gone {
			return failure(err)
		}
	}
	return nil
}

// guidance returns system prompt sections added by tools for cfg by comparing prompts built with and without tools, or nil on error.
func (s *service) guidance(ctx context.Context, cfg *config.Config, tools []string) []string {
	without, err := s.prompts.Sections(ctx, &prompt.Env{Config: cfg})
	if err != nil {
		return nil
	}
	with, err := s.prompts.Sections(ctx, &prompt.Env{Config: cfg, Tools: tools})
	if err != nil {
		return nil
	}
	var out []string
	for _, section := range with {
		text := strings.TrimSpace(section.Text)
		if text != "" && !slices.ContainsFunc(without, func(other prompt.Section) bool { return strings.TrimSpace(other.Text) == text }) {
			out = append(out, text)
		}
	}
	return out
}

// Page returns a transcript page for the resolved target session using the requested view (defaulting to active), pagination
// parameters, lineage flag, and optional tool preview truncation.
func (s *service) Page(ctx context.Context, request *sessionsv1.PageRequest) (*sessionsv1.PageResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, err := ReadTarget(ctx, store, profile, request.GetId())
	if err != nil {
		return nil, err
	}
	view := sessions.Model
	if word := request.GetView(); word != "" {
		var known bool
		if view, known = sessions.ViewOf(word); !known {
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "view", "View must be active, display, or all."))
		}
	}
	read := sessions.Read{View: view, Offset: int(request.GetOffset()), Latest: request.GetLatest(), After: request.GetAfter(),
		Lineage: request.GetIncludeLineage()}
	if request.Limit != nil {
		limit := int(request.GetLimit())
		read.Limit = &limit
	}
	if token := request.GetBefore(); token != "" {
		before, err := sessions.DecodeCursor(token)
		if err != nil {
			return nil, failure(err)
		}
		read.Before = &before
	}
	if chars := request.GetToolPreviewChars(); chars != 0 {
		read.Previews = Previews(s.tools, profile, int(chars))
	}
	// Reactions are populated by the store.
	page, err := store.Page(ctx, target, read)
	if err != nil {
		return nil, failure(err)
	}
	out := &sessionsv1.PageResponse{Messages: s.displayed(ctx, s.config.In(profile), page.Messages), HasMore: page.More}
	if page.Next != nil {
		out.NextCursor = page.Next.Encode()
	}
	return out, nil
}

// Visible returns a redactor that strips reasoning blocks, surrounding whitespace, recalled-memory fences, and secrets from model commentary or replies.
func Visible(cfg *config.Config) func(text string) string {
	return func(text string) string {
		return terminal.RedactReply(cfg, memory.Unfenced(strings.TrimSpace(transport.StripReasoning(text))))
	}
}

// Projection returns a message projector for cfg and stores, enabling commentary extraction only when configured in stores.
func Projection(cfg *config.Config, stores *sessions.Registry) func(*sessionsv1.Message) *sessionsv1.Message {
	enabled, visible := stores != nil && stores.Commentary(cfg), Visible(cfg)
	return func(m *sessionsv1.Message) *sessionsv1.Message {
		return sessions.Project(m, enabled, visible)
	}
}

// projection builds a message projector for cfg using the service's session registry.
func (s *service) projection(cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	var stores *sessions.Registry
	if s.sessions != nil {
		stores = &s.sessions.Registry
	}
	return Projection(cfg, stores)
}

// shown returns a projector that transforms a message, redacts hidden tool call arguments, and localizes tool labels.
func (s *service) shown(ctx context.Context, cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	project := s.projection(cfg)
	return func(m *sessionsv1.Message) *sessionsv1.Message {
		return s.showMessage(ctx, cfg, project(m))
	}
}

// displayed projects messages for display, redacts hidden tool call arguments, and labels tool calls in the caller's language.
func (s *service) displayed(ctx context.Context, cfg *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if len(messages) == 0 {
		return messages
	}
	project := s.projection(cfg)
	out := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		out[i] = project(m)
	}
	return s.showMessages(ctx, cfg, out)
}

// Expand returns a single displayed message with full content from the target session (or its resume lineage), or empty if hidden or rewound.
func (s *service) Expand(ctx context.Context, request *sessionsv1.ExpandRequest) (*sessionsv1.ExpandResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, err := ReadTarget(ctx, store, profile, request.GetId())
	if err != nil {
		return nil, err
	}
	// Reactions are populated by store.Expand.
	message, err := store.Expand(ctx, target, request.GetMessage(), request.GetLineage())
	if err != nil {
		return nil, failure(err)
	}
	if message == nil {
		return &sessionsv1.ExpandResponse{}, nil
	}
	return &sessionsv1.ExpandResponse{Message: s.shown(ctx, s.config.In(profile))(message)}, nil
}

// Timeline lists up to limit user prompts in the session and its compression lineage after slot after (defaulting to TimelineLimit).
func (s *service) Timeline(ctx context.Context, request *sessionsv1.TimelineRequest) (*sessionsv1.TimelineResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, err := ReadTarget(ctx, store, profile, request.GetId())
	if err != nil {
		return nil, err
	}
	limit := int(request.GetLimit())
	if limit == 0 {
		limit = sessions.TimelineLimit
	}
	timeline, err := store.Timeline(ctx, target, limit, request.GetAfter())
	if err != nil {
		return nil, failure(err)
	}
	entries := make([]*sessionsv1.TimelineEntry, len(timeline.Entries))
	for i, entry := range timeline.Entries {
		entries[i] = &sessionsv1.TimelineEntry{Message: entry.Message, SessionId: entry.Session, Role: entry.Role, Preview: entry.Preview,
			Time: stamp(entry.Time), Display: entry.Display, Summary: entry.Summary, Slot: entry.Slot}
	}
	return &sessionsv1.TimelineResponse{Entries: entries, Limit: int32(timeline.Limit), After: timeline.After, Returned: int32(timeline.Returned),
		Total: int32(timeline.Total), More: timeline.More, Next: timeline.Next}, nil
}

// Jump returns a page of displayed messages starting at a given prompt (defaulting to JumpLimit), optionally truncating long tool results.
func (s *service) Jump(ctx context.Context, request *sessionsv1.JumpRequest) (*sessionsv1.JumpResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, err := ReadTarget(ctx, store, profile, request.GetId())
	if err != nil {
		return nil, err
	}
	limit := int(request.GetLimit())
	if limit == 0 {
		limit = sessions.JumpLimit
	}
	var previews *sessions.Previews
	if chars := request.GetToolPreviewChars(); chars != 0 {
		previews = Previews(s.tools, profile, int(chars))
	}
	// Reactions are populated by the store.
	page, err := store.Jump(ctx, target, request.GetMessage(), limit, previews)
	if err != nil {
		return nil, failure(err)
	}
	if page == nil {
		return &sessionsv1.JumpResponse{}, nil
	}
	out := &sessionsv1.JumpResponse{Found: true, Messages: s.displayed(ctx, s.config.In(profile), page.Messages), HasOlder: page.Older, HasNewer: page.Newer, Message: page.Message,
		Limit: int32(page.Limit), Returned: int32(page.Returned), Offset: int32(page.Offset), Total: int32(page.Total)}
	if page.Next != nil {
		out.NextCursor = page.Next.Encode()
	}
	return out, nil
}

// Previews builds truncation rules for chars characters from tools registered for profile, returning text-only defaults if registry is nil.
func Previews(registry *tools.Registry, profile string, chars int) *sessions.Previews {
	previews := &sessions.Previews{Chars: chars}
	if registry == nil {
		return previews
	}
	for _, def := range registry.Tools() {
		if def.Name == "" || (def.Profile != "" && def.Profile != profile) {
			continue
		}
		// Keep outputs intact for command-running tools that may deliver messages to other agents.
		if def.Runs == tools.RunsCommands && !slices.Contains(previews.Commands, def.Name) {
			previews.Commands = append(previews.Commands, def.Name)
		}
		// Whole-output tools do not need envelope truncation rules.
		if def.Preview.Whole {
			if !slices.Contains(previews.Whole, def.Name) {
				previews.Whole = append(previews.Whole, def.Name)
			}
			continue
		}
		if def.Preview.Long && !slices.Contains(previews.Long, def.Name) {
			previews.Long = append(previews.Long, def.Name)
		}
		if len(def.Preview.Bodies) > 0 || len(def.Preview.Scalars) > 0 {
			previews.Envelopes = append(previews.Envelopes, sessions.Envelope{Tools: []string{def.Name}, Bodies: slices.Clone(def.Preview.Bodies),
				Scalars: slices.Clone(def.Preview.Scalars)})
		}
	}
	return previews
}

// ReadTarget resolves the backing transcript session ID for id in profile (via creation receipt if present, otherwise ResumeTarget) and
// verifies profile ownership.
func ReadTarget(ctx context.Context, store sessions.Store, profile, id string) (string, error) {
	return readTarget(ctx, store, profile, id, true)
}

// readTarget resolves the target session for id in profile, following ResumeTarget when resume is true or Segments otherwise for unreceipted sessions.
func readTarget(ctx context.Context, store sessions.Store, profile, id string, resume bool) (string, error) {
	if err := ofProfile(ctx, store, profile, id); err != nil {
		return "", err
	}
	marks, err := store.Bindings().Marks(ctx, id, "")
	if err != nil {
		return "", failure(err)
	}
	if marks.Receipt {
		receipt, err := store.Bindings().Receipt(ctx, id)
		if err != nil {
			return "", failure(err)
		}
		if receipt.Session != id {
			return "", failure(fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "Creation receipt points to a different session."))
		}
		restored, err := store.Bindings().Restorable(ctx, receipt)
		if err != nil {
			return "", failure(err)
		}
		target := restored.Target()
		if target == "" {
			return "", failure(fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "Creation receipt has no target transcript."))
		}
		// Ensure receipt-backed lineage stays within the requested profile and exists in the store.
		lineage, err := store.ResumeLineage(ctx, target)
		if err != nil {
			return "", failure(err)
		}
		if len(lineage) == 0 {
			lineage = []string{target}
		}
		for _, segment := range lineage {
			if err := ofProfile(ctx, store, profile, segment); err != nil {
				return "", err
			}
		}
		return target, nil
	}
	target := id
	if resume {
		if target, err = store.ResumeTarget(ctx, id); err != nil {
			return "", failure(err)
		}
	} else {
		segments, err := store.Segments(ctx, []string{id})
		if err != nil {
			return "", failure(err)
		}
		target = cmp.Or(segments[id], id)
	}
	if target != id {
		if err := ofProfile(ctx, store, profile, target); err != nil {
			return "", err
		}
	}
	return target, nil
}

// ofProfile verifies that id exists and belongs to profile, returning ErrNotFound for either mismatch.
func ofProfile(ctx context.Context, store sessions.Store, profile, id string) error {
	session, err := store.Get(ctx, id)
	if err != nil {
		return failure(err)
	}
	if session.GetProfile() != profile {
		return sessions.ErrNotFound
	}
	return nil
}

// Stored reads a page of the stored transcript for a session in the requested or active profile via StoredPage.
func (s *service) Stored(ctx context.Context, request *sessionsv1.StoredRequest) (*sessionsv1.StoredResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return StoredPage(ctx, store, cfg, request, s.shown(ctx, cfg))
}

// StoredPage returns a snapshot page of a session's stored transcript (up to limit rows or 2 MiB, defaulting to 100 rows) without
// attaching an agent or mutating state, expanding compaction handoffs and preceding tool calls as needed. Forward (oldest-first) reads
// return cursors that reject non-append mutations, while reverse (latest) reads page backward without resuming.
func StoredPage(ctx context.Context, store sessions.Store, cfg *config.Config, request *sessionsv1.StoredRequest,
	shown func(*sessionsv1.Message) *sessionsv1.Message) (*sessionsv1.StoredResponse, error) {
	id := request.GetId()
	if id == "" {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "id", "Session ID is required."))
	}
	limit := int(request.GetLimit())
	if limit == 0 {
		limit = storedLimit
	}
	if limit < 1 || limit > storedRows {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "limit", "Page limit must be between 1 and 500."))
	}
	order := storedOldest
	if request.GetLatest() {
		order = storedLatest
	}
	var held *storedCursor
	if token := request.GetCursor(); token != "" {
		cursor, err := decodeStored(token, id, order)
		if err != nil {
			return nil, failure(err)
		}
		held = &cursor
	}
	target, err := readTarget(ctx, store, cfg.Profile(), id, false)
	if err != nil {
		return nil, err
	}
	lineage, err := store.ResumeLineage(ctx, target)
	if err != nil {
		return nil, failure(err)
	}
	if len(lineage) == 0 {
		lineage = []string{target}
	}
	r := &storedRead{store: store, target: target, lineage: lineage, latest: order == storedLatest, limit: limit,
		inline: request.GetInlineImages(), guard: max(0, int64(cfg.GetInt(sessionsconfig.MaxResumeMessages))), shown: shown}
	result, err := r.poll(ctx, held)
	if err != nil {
		return nil, failure(err)
	}
	out := &sessionsv1.StoredResponse{Messages: result.messages, HasMore: result.more, Revision: result.revision, Restarted: result.reset}
	if result.next.key != nil || !r.latest {
		out.NextCursor = result.next.encode(id, order)
	}
	return out, nil
}

// Stored transcript paging limits, retry counts, cursor tag, and ordering names.
const (
	storedRows   = 500
	storedLimit  = 100
	storedBytes  = 2 << 20
	storedRun    = 64
	storedTag    = "s1"
	storedChars  = 1024
	storedTries  = 4
	storedOldest = "oldest"
	storedLatest = "latest"
)

// Synthetic message display kinds inserted during stored transcript paging.
const (
	handoffDisplay = "compaction"
	contextDisplay = "hidden"
)

// storedKey identifies a cursor position by display order index, first durable row ID, and partial group item offset (sent). Position 0
// denotes a standalone compaction summary keyed by summary ID.
type storedKey struct {
	position, durable, sent int64
}

// storedCursor stores pagination state across pages: edge key, segment ID, highest row ID read, append-detection counts (oldest-first), and
// whether the full lineage is included.
type storedCursor struct {
	key     *storedKey
	segment string
	through int64
	state   *sessions.CursorState
	whole   bool
}

// encode serializes the cursor for id and order into an unpadded base64url JSON token.
func (c storedCursor) encode(id, order string) string {
	key := []int64{}
	if c.key != nil {
		key = append(key, c.key.position, c.key.durable)
		if c.key.sent > 0 {
			key = append(key, c.key.sent)
		}
	}
	var segment, through, state any
	if c.segment != "" {
		segment = c.segment
	}
	if c.state != nil {
		through, state = c.through, []int64{c.state.Live, c.state.Inactive, c.state.Revision}
	}
	// Primitives always marshal cleanly.
	raw, _ := json.Marshal([]any{storedTag, id, order, key, segment, through, state, c.whole})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeStored validates and decodes a stored transcript cursor for id and order, rejecting malformed, oversized, out-of-range, or
// mismatched tokens with invalid_params.
func decodeStored(token, id, order string) (storedCursor, error) {
	invalid := fault.Refuse(fault.ReasonInvalidParams, "cursor", "Invalid page cursor.")
	if len(token) > storedChars {
		return storedCursor{}, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	if err != nil {
		return storedCursor{}, invalid
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) != 8 {
		return storedCursor{}, invalid
	}
	tag, tagged := jsonText(parts[0])
	session, named := jsonText(parts[1])
	ordered, given := jsonText(parts[2])
	if !tagged || !named || !given || tag != storedTag || session != id || ordered != order {
		return storedCursor{}, invalid
	}
	oldest := order == storedOldest
	key, ok := jsonCounts(parts[3])
	if !ok || (len(key) != 2 && len(key) != 3 && (!oldest || len(key) != 0)) || (len(key) == 3 && key[2] == 0) {
		return storedCursor{}, invalid
	}
	var cursor storedCursor
	if len(key) > 0 {
		cursor.key = &storedKey{position: key[0], durable: key[1]}
		if len(key) == 3 {
			cursor.key.sent = key[2]
		}
	}
	if err := json.Unmarshal(parts[7], &cursor.whole); err != nil || jsonNull(parts[7]) {
		return storedCursor{}, invalid
	}
	segment, hasSegment := jsonText(parts[4])
	if !hasSegment && !jsonNull(parts[4]) {
		return storedCursor{}, invalid
	}
	if !oldest {
		if !jsonNull(parts[5]) || !jsonNull(parts[6]) || (hasSegment && (cursor.whole || segment == "")) {
			return storedCursor{}, invalid
		}
		cursor.segment = segment
		return cursor, nil
	}
	through, counted := jsonCount(parts[5])
	state, stated := jsonCounts(parts[6])
	if !hasSegment || segment == "" || !counted || !stated || len(state) != 3 {
		return storedCursor{}, invalid
	}
	cursor.segment, cursor.through = segment, through
	cursor.state = &sessions.CursorState{Live: state[0], Inactive: state[1], Revision: state[2]}
	return cursor, nil
}

// jsonNull reports whether value is JSON null.
func jsonNull(value json.RawMessage) bool {
	return strings.TrimSpace(string(value)) == "null"
}

// jsonText decodes value as a JSON string.
func jsonText(value json.RawMessage) (string, bool) {
	var text string
	if jsonNull(value) || json.Unmarshal(value, &text) != nil {
		return "", false
	}
	return text, true
}

// jsonCount parses value as a non-negative base-10 int64.
func jsonCount(value json.RawMessage) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64)
	return n, err == nil && n >= 0
}

// jsonCounts decodes value as an array of non-negative int64 values.
func jsonCounts(value json.RawMessage) ([]int64, bool) {
	var parts []json.RawMessage
	if jsonNull(value) || json.Unmarshal(value, &parts) != nil {
		return nil, false
	}
	out := make([]int64, len(parts))
	for i, part := range parts {
		n, ok := jsonCount(part)
		if !ok {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// storedRead configures target context for reading a stored transcript page.
type storedRead struct {
	store   sessions.Store
	target  string
	lineage []string
	latest  bool
	limit   int
	guard   int64
	// Whether to keep inline image bytes on returned rows.
	inline bool
	// Optional per-message display transform; nil leaves rows unchanged.
	shown func(*sessionsv1.Message) *sessionsv1.Message
}

// storedResult stores a decoded stored page, its next cursor, reset flag, and transcript revision.
type storedResult struct {
	messages []*sessionsv1.Message
	next     storedCursor
	more     bool
	reset    bool
	revision int64
}

// poll reads a page under OneRead retries. Pinned transactions fail with storage_unavailable after storedTries unstable reads; unpinned
// stores fall back to the newest page (latest) or a forced-reset cursor (oldest-first).
func (r *storedRead) poll(ctx context.Context, held *storedCursor) (storedResult, error) {
	var result storedResult
	whole := false
	for try := range storedTries {
		consistent, pinned, err := r.store.OneRead(ctx, func(ctx context.Context) error {
			var err error
			if whole, err = r.scope(ctx); err != nil {
				return err
			}
			result, err = r.read(ctx, held, whole)
			return err
		})
		if err != nil {
			return storedResult{}, err
		}
		if consistent {
			return result, nil
		}
		if pinned || try == 0 {
			continue
		}
		if r.latest {
			return result, nil
		}
		page, err := r.page(ctx, nil, whole)
		if err != nil {
			return storedResult{}, err
		}
		unproven := sessions.CursorState{Live: math.MaxInt64, Inactive: math.MaxInt64, Revision: math.MaxInt64}
		return storedResult{messages: page.messages, more: page.more, reset: true, revision: result.revision,
			next: storedCursor{key: page.key, segment: r.target, through: page.through, state: &unproven, whole: whole}}, nil
	}
	return storedResult{}, fault.Refuse(fault.ReasonStorageUnavailable, "", "Transcript read did not stabilize; please retry.")
}

// scope reports whether the read spans all segments in the lineage (multi-segment lineage within MaxResumeMessages) or only the current segment.
func (r *storedRead) scope(ctx context.Context) (bool, error) {
	if len(r.lineage) < 2 {
		return false, nil
	}
	_, err := r.store.ResumeSize(ctx, r.target, r.guard, false)
	if _, over := errors.AsType[*sessions.ResumeTooLarge](err); over {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// read loads a single page in the given scope, resetting the input cursor if scope or target segment changed.
func (r *storedRead) read(ctx context.Context, held *storedCursor, whole bool) (storedResult, error) {
	if held != nil && held.whole != whole {
		held = nil
	}
	if r.latest {
		// Single-segment keys are bound to that segment ID, so segment rotation resets the cursor.
		if held != nil && !whole && held.segment != r.target {
			held = nil
		}
		var after *storedKey
		if held != nil {
			after = held.key
		}
		page, err := r.page(ctx, after, whole)
		if err != nil {
			return storedResult{}, err
		}
		// Read the transcript revision through the highest returned row ID across the lineage.
		state, err := r.store.CursorState(ctx, r.target, page.through, r.lineage)
		if err != nil {
			return storedResult{}, err
		}
		next := storedCursor{key: page.key, whole: whole}
		if !whole {
			next.segment = r.target
		}
		return storedResult{messages: page.messages, next: next, more: page.more, reset: held == nil, revision: state.Revision}, nil
	}
	holds := false
	if held != nil && held.segment == r.target && held.state != nil {
		state, err := r.store.CursorState(ctx, r.target, held.through, r.lineage)
		if err != nil {
			return storedResult{}, err
		}
		holds = state == *held.state
	}
	var after *storedKey
	var through int64
	if holds {
		after, through = held.key, held.through
	}
	page, err := r.page(ctx, after, whole)
	if err != nil {
		return storedResult{}, err
	}
	through = max(through, page.through)
	state, err := r.store.CursorState(ctx, r.target, through, r.lineage)
	if err != nil {
		return storedResult{}, err
	}
	key := page.key
	if key == nil {
		key = after
	}
	return storedResult{messages: page.messages, more: page.more, reset: !holds, revision: state.Revision,
		next: storedCursor{key: key, segment: r.target, through: through, state: &state, whole: whole}}, nil
}

// storedPage stores a display-ordered page of rows along with its next cursor key, max row ID, and more flag.
type storedPage struct {
	messages []*sessionsv1.Message
	key      *storedKey
	through  int64
	more     bool
}

// storedItem indexes a window message (slot == len(handoffs)) or one of its preceding compaction handoffs (slot < len(handoffs)).
type storedItem struct {
	index, slot int
}

// storedHandoff represents a compaction summary row and the number of compacted messages parsed from its footer.
type storedHandoff struct {
	row       *sessionsv1.Message
	compacted int
}

// page reads up to limit rows past after (resuming inside a handoff group when sent > 0), keeping tool results attached and halving until under storedBytes.
func (r *storedRead) page(ctx context.Context, after *storedKey, whole bool) (storedPage, error) {
	w, err := r.window(ctx, after, r.limit+storedRun, whole)
	if err != nil {
		return storedPage{}, err
	}
	handoffs, alone, err := r.handoffs(ctx, w, after)
	if err != nil {
		return storedPage{}, err
	}
	// Append standalone compaction summaries at the newest end of the window.
	if len(alone) > 0 {
		w.rows, w.keys = slices.Clip(w.rows), slices.Clip(w.keys)
		for _, standing := range alone {
			w.rows = append(w.rows, standing.row)
			w.keys = append(w.keys, storedKey{durable: standing.row.GetId()})
			handoffs = append(handoffs, nil)
		}
		if !r.latest {
			edge := w.keys[len(w.keys)-1]
			w.edge = &edge
		}
	}
	items := storedItems(w.keys, handoffs, r.latest, after)
	results := make([]bool, len(items))
	for i, item := range items {
		results[i] = item.slot == len(handoffs[item.index]) && w.rows[item.index].GetRole() == sessionsv1.Role_ROLE_TOOL
	}
	project := func(taken int) ([]*sessionsv1.Message, error) {
		chosen := slices.Clone(items[:taken])
		slices.SortFunc(chosen, func(a, b storedItem) int { return cmp.Or(cmp.Compare(a.index, b.index), cmp.Compare(a.slot, b.slot)) })
		var rows, shown []*sessionsv1.Message
		for _, item := range chosen {
			if item.slot < len(handoffs[item.index]) {
				rows = append(rows, handoffs[item.index][item.slot].row)
				continue
			}
			rows, shown = append(rows, w.rows[item.index]), append(shown, w.rows[item.index])
		}
		calls, err := callContext(ctx, r.store, shown, w.segments)
		if err != nil {
			return nil, err
		}
		rows = append(calls, rows...)
		if r.shown != nil {
			for i, m := range rows {
				rows[i] = r.shown(m)
			}
		}
		return rows, nil
	}
	projected, taken, err := fitPage(project, results, r.latest, takePage(results, r.latest, r.limit))
	if err != nil {
		return storedPage{}, err
	}
	out := storedPage{messages: projected}
	for _, item := range items[:taken] {
		out.through = max(out.through, w.rows[item.index].GetId())
	}
	if taken < len(items) {
		last := items[taken-1]
		key := w.keys[last.index]
		key.sent = sentOf(handoffs, r.latest, last)
		out.key, out.more = &key, true
		return out, nil
	}
	// Reverse reads omit the cursor past the oldest page; forward reads preserve a cursor at the edge or starting point for polling.
	switch {
	case r.latest && w.beyond:
		out.key = w.edge
	case !r.latest:
		out.key = cmp.Or(w.edge, after)
	}
	out.more = w.beyond
	return out, nil
}

// storedWindow stores display-ordered messages, cursor keys, segment list, and handoff/holder lookup hooks for a window.
type storedWindow struct {
	rows     []*sessionsv1.Message
	keys     []storedKey
	beyond   bool
	edge     *storedKey
	segments []string
	earlier  func(ctx context.Context, candidates []*sessionsv1.Message) (map[sessions.Handoff]bool, error)
	// Returns the window index of the first message after summary id (negative if before window, nil for single-segment reads).
	holder func(id int64) (int, bool)
}

// window fetches up to count messages from the full lineage or current segment, stripping inline image bytes unless inline is set.
func (r *storedRead) window(ctx context.Context, after *storedKey, count int, whole bool) (storedWindow, error) {
	var w storedWindow
	var err error
	if whole {
		w, err = r.lineageWindow(ctx, after, count)
	} else {
		w, err = r.segmentWindow(ctx, after, count)
	}
	if err != nil || r.inline {
		return w, err
	}
	// Strip image bytes to keep page size small while preserving MIME types (Expand fetches full media).
	for _, m := range w.rows {
		for _, media := range m.GetMedia() {
			media.Data = nil
		}
	}
	return w, nil
}

// lineageWindow loads the deduplicated multi-segment lineage keyed by durable message ID and slices count items past after.
func (r *storedRead) lineageWindow(ctx context.Context, after *storedKey, count int) (storedWindow, error) {
	generations, err := r.store.Generations(ctx, r.target, r.lineage)
	if err != nil {
		return storedWindow{}, err
	}
	keys := make([]storedKey, len(generations))
	for i, paged := range generations {
		keys[i] = storedKey{position: paged.Key.Durable, durable: paged.Key.Durable}
	}
	exact, inclusive := -1, 0
	if after != nil {
		exact = slices.IndexFunc(keys, func(k storedKey) bool { return k.durable == after.durable })
		if after.sent > 0 {
			inclusive = 1
		}
	}
	var start, end int
	var beyond bool
	var edge *storedKey
	if r.latest {
		end = len(keys)
		switch {
		case after == nil:
		case exact >= 0:
			end = exact + inclusive
		default:
			if at := slices.IndexFunc(keys, func(k storedKey) bool { return k.durable >= after.durable }); at >= 0 {
				end = at
			}
		}
		start = max(0, end-count)
		beyond = start > 0
		if start < end {
			edge = &keys[start]
		}
	} else {
		switch {
		case after == nil:
		case exact >= 0:
			start = exact - inclusive + 1
		default:
			start = len(keys)
			if at := slices.IndexFunc(keys, func(k storedKey) bool { return k.durable > after.durable }); at >= 0 {
				start = at
			}
		}
		end = min(start+count, len(keys))
		beyond = start+count < len(keys)
		if start < end {
			edge = &keys[end-1]
		}
	}
	w := storedWindow{keys: keys[start:end], beyond: beyond, edge: edge, segments: r.lineage}
	for _, paged := range generations[start:end] {
		w.rows = append(w.rows, paged.Message)
	}
	var before []int64
	for _, paged := range generations[:start] {
		if paged.Message.GetId() != 0 {
			before = append(before, paged.Message.GetId())
		}
	}
	holder := func(id int64) (int, bool) {
		at := slices.IndexFunc(keys, func(k storedKey) bool { return k.durable > id })
		if at < 0 {
			return 0, false
		}
		return at - start, true
	}
	w.holder = holder
	w.earlier = func(ctx context.Context, _ []*sessionsv1.Message) (map[sessions.Handoff]bool, error) {
		if len(before) == 0 {
			return map[sessions.Handoff]bool{}, nil
		}
		found, err := r.store.HandoffRows(ctx, before, r.lineage)
		if err != nil {
			return nil, err
		}
		var held []*sessionsv1.Message
		for _, id := range before {
			held = append(held, found[id]...)
		}
		for _, m := range found[0] {
			if at, placed := holder(m.GetId()); placed && at < 0 {
				held = append(held, m)
			}
		}
		return occurrences(held), nil
	}
	return w, nil
}

// segmentWindow loads a single keyset page from the current segment and prepares earlier-handoff deduplication.
func (r *storedRead) segmentWindow(ctx context.Context, after *storedKey, count int) (storedWindow, error) {
	var from *sessions.PageKey
	if after != nil {
		// Standalone compaction summaries have position 0, so fall back to their durable summary ID.
		from = &sessions.PageKey{Position: cmp.Or(after.position, after.durable), Durable: after.durable}
	}
	page, err := r.store.SegmentPage(ctx, r.target, r.latest, from, count, after != nil && after.sent > 0)
	if err != nil {
		return storedWindow{}, err
	}
	w := storedWindow{beyond: page.Full, segments: []string{r.target}}
	for _, paged := range page.Messages {
		w.rows = append(w.rows, paged.Message)
		w.keys = append(w.keys, storedKey{position: paged.Key.Position, durable: paged.Key.Durable})
	}
	if page.Edge != nil {
		w.edge = &storedKey{position: page.Edge.Position, durable: page.Edge.Durable}
	}
	start := page.Start
	if len(page.Messages) == 0 && !r.latest {
		// Forward empty pages sit past all existing messages.
		start = math.MaxInt64
	}
	w.earlier = func(ctx context.Context, candidates []*sessionsv1.Message) (map[sessions.Handoff]bool, error) {
		if start == 0 {
			return map[sessions.Handoff]bool{}, nil
		}
		asked := make([]sessions.Handoff, len(candidates))
		for i, m := range candidates {
			asked[i] = handoffOf(m)
		}
		held, err := r.store.HandoffsBefore(ctx, r.target, start, asked)
		if err != nil {
			return nil, err
		}
		return occurrences(held), nil
	}
	return w, nil
}

// handoffs collects deduplicated compaction summary rows before each window row, plus standalone summaries at the newest end when no
// message follows them yet.
func (r *storedRead) handoffs(ctx context.Context, w storedWindow, after *storedKey) ([][]storedHandoff, []storedHandoff, error) {
	out := make([][]storedHandoff, len(w.rows))
	var ids []int64
	for _, m := range w.rows {
		if m.GetId() != 0 {
			ids = append(ids, m.GetId())
		}
	}
	named := r.latest && after != nil && after.position == 0 && after.sent == 0
	ending := (!r.latest && !w.beyond) || (r.latest && after == nil)
	asked := ids
	if named {
		asked = append(slices.Clone(ids), after.durable)
	}
	var found map[int64][]*sessionsv1.Message
	if len(asked) > 0 || ending {
		var err error
		if found, err = r.store.HandoffRows(ctx, asked, w.segments); err != nil {
			return nil, nil, err
		}
	}
	place := func(id int64) (int, bool) {
		if w.holder == nil {
			return 0, false
		}
		return w.holder(id)
	}
	// Route standalone summaries either before the window row that follows them or into the trailing standalone list.
	lead := map[int][]*sessionsv1.Message{}
	var standing, sent []*sessionsv1.Message
	var spot int
	var spotted bool
	if named {
		spot, spotted = place(after.durable)
	}
	for _, m := range found[0] {
		at, placed := place(m.GetId())
		switch {
		case placed && at >= 0 && at < len(w.rows):
			lead[at] = append(lead[at], m)
		case named && m.GetId() >= after.durable:
			sent = append(sent, m)
		case named:
			if placed == spotted && at == spot {
				standing = append(standing, m)
			}
		case placed || !ending:
		case after == nil || m.GetId() > after.durable:
			standing = append(standing, m)
		default:
			sent = append(sent, m)
		}
	}
	// In reverse order, keep summaries preceding the cursor's standalone summary even if newer messages arrived.
	if named {
		for _, m := range found[after.durable] {
			switch {
			case m.GetId() >= after.durable:
				sent = append(sent, m)
			case !slices.ContainsFunc(standing, func(s *sessionsv1.Message) bool { return s.GetId() == m.GetId() }):
				standing = append(standing, m)
			}
		}
	}
	slices.SortFunc(standing, func(a, b *sessionsv1.Message) int { return cmp.Compare(a.GetId(), b.GetId()) })
	var candidates []*sessionsv1.Message
	for i, m := range w.rows {
		if m.GetId() != 0 {
			candidates = append(append(candidates, lead[i]...), found[m.GetId()]...)
		}
	}
	candidates = append(candidates, standing...)
	seen := map[sessions.Handoff]bool{}
	if len(candidates) > 0 {
		var err error
		if seen, err = w.earlier(ctx, candidates); err != nil {
			return nil, nil, err
		}
	}
	for i, m := range w.rows {
		if m.GetId() == 0 {
			continue
		}
		for _, held := range slices.Concat(lead[i], found[m.GetId()]) {
			occurrence := handoffOf(held)
			if seen[occurrence] {
				continue
			}
			summary, compacted, ok := compactionSummary(held)
			if !ok {
				continue
			}
			seen[occurrence] = true
			out[i] = append(out[i], storedHandoff{row: handoffRow(held, summary, compacted), compacted: compacted})
		}
	}
	for occurrence := range occurrences(sent) {
		seen[occurrence] = true
	}
	var alone []storedHandoff
	for _, m := range standing {
		occurrence := handoffOf(m)
		if seen[occurrence] {
			continue
		}
		summary, compacted, ok := compactionSummary(m)
		if !ok {
			continue
		}
		seen[occurrence] = true
		alone = append(alone, storedHandoff{row: handoffRow(m, summary, compacted), compacted: compacted})
	}
	return out, alone, nil
}

// handoffOf builds the deduplication key for a stored handoff message.
func handoffOf(m *sessionsv1.Message) sessions.Handoff {
	return sessions.Handoff{UID: m.GetUid(), Text: m.GetText()}
}

// occurrences returns the set of handoff keys present in messages.
func occurrences(messages []*sessionsv1.Message) map[sessions.Handoff]bool {
	out := map[sessions.Handoff]bool{}
	for _, m := range messages {
		if _, _, ok := compactionSummary(m); ok {
			out[handoffOf(m)] = true
		}
	}
	return out
}

// handoffRow constructs a synthetic compaction system message row from a stored handoff.
func handoffRow(m *sessionsv1.Message, summary string, compacted int) *sessionsv1.Message {
	row := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summary, Id: m.GetId(), Summary: true, Display: handoffDisplay,
		Absorbed: slices.Clone(m.GetAbsorbed()), CompactedMessages: int32(min(compacted, math.MaxInt32))}
	if at := m.GetTime(); at != nil && at.AsTime().After(time.Unix(0, 0)) {
		row.Time = at
	}
	return row
}

var (
	// compactedCount matches the compacted message count in the recovery footer.
	compactedCount = lazyRegexp(`The ([0-9][0-9,]*) compacted messages? remains? fully preserved`)
	// blankRuns collapses three or more consecutive newlines.
	blankRuns = lazyRegexp(`\n{3,}`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// compactionSummary extracts the reader-facing summary text and recovery-footer compacted count from a handoff message, stripping prompt
// markers, quoted user sections, and historical-only lines.
func compactionSummary(m *sessionsv1.Message) (string, int, bool) {
	if !contexts.IsSummary(m) {
		return "", 0, false
	}
	text := summaryBody(contexts.Text(m))
	sections := map[string]string{}
	for _, heading := range []string{contexts.QuotedUsersHeading, contexts.RecoveryHeading} {
		start := strings.Index(text, heading)
		if start < 0 {
			continue
		}
		end := strings.Index(text[start+len(heading):], "\n## ")
		if end < 0 {
			sections[heading], text = text[start:], text[:start]
			continue
		}
		end += start + len(heading)
		sections[heading], text = text[start:end], text[:start]+text[end+1:]
	}
	footer, ok := sections[contexts.RecoveryHeading]
	if !ok {
		footer = text
	}
	count := 0
	if found := compactedCount().FindAllStringSubmatch(footer, -1); len(found) > 0 {
		count, _ = strconv.Atoi(strings.ReplaceAll(found[len(found)-1][1], ",", ""))
	}
	lines := strings.Split(text, "\n")
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.TrimSpace(line) == contexts.HistoricalOnly })
	return strings.TrimSpace(blankRuns().ReplaceAllString(strings.Join(lines, "\n"), "\n\n")), count, true
}

// summaryBody strips any merged message prefix, handoff opener, and trailing end marker from a summary body.
func summaryBody(text string) string {
	text = strings.TrimSpace(text)
	if _, after, found := strings.Cut(text, contexts.Delimiter); found {
		text = strings.TrimSpace(after)
	}
	for _, opening := range []string{contexts.Handoff, sessions.SummaryPrefix} {
		if rest, ok := strings.CutPrefix(text, opening); ok {
			text = strings.TrimLeftFunc(rest, unicode.IsSpace)
			break
		}
	}
	if i := strings.Index(text, contexts.EndMarker); i >= 0 {
		text = strings.TrimRightFunc(text[:i], unicode.IsSpace)
	}
	return text
}

// storedItems expands window messages and their handoffs into reading-order items, skipping items already sent according to after.
func storedItems(keys []storedKey, handoffs [][]storedHandoff, latest bool, after *storedKey) []storedItem {
	var groups [][]storedItem
	for n := range keys {
		index := n
		if latest {
			index = len(keys) - 1 - n
		}
		group := make([]storedItem, len(handoffs[index])+1)
		for slot := range group {
			group[slot] = storedItem{index: index, slot: slot}
		}
		if latest {
			slices.Reverse(group)
		}
		groups = append(groups, group)
	}
	if len(groups) > 0 && after != nil && after.sent > 0 && keys[groups[0][0].index].durable == after.durable {
		first, sent := groups[0], int(min(after.sent, math.MaxInt32))
		if latest {
			// Take the remaining unsent handoffs from the tail of the reversed group without re-emitting first[0].
			start := min(max(1, len(first)-sent), len(first))
			groups[0] = first[start:]
		} else {
			groups[0] = first[min(sent, len(first)):]
		}
	}
	// Forward after a standalone summary: skip leading handoffs already sent up through after.durable.
	if len(groups) > 0 && !latest && after != nil && after.position == 0 && after.sent == 0 {
		first := groups[0]
		held := handoffs[first[0].index]
		sent := 0
		for sent < len(held) && held[sent].row.GetId() <= after.durable {
			sent++
		}
		groups[0] = first[sent:]
	}
	return slices.Concat(groups...)
}

// sentOf returns the group item offset to encode in the next cursor, or 0 when item finishes its group.
func sentOf(handoffs [][]storedHandoff, latest bool, item storedItem) int64 {
	if latest {
		return int64(item.slot)
	}
	if item.slot == len(handoffs[item.index]) {
		return 0
	}
	return int64(item.slot + 1)
}

// farEdge returns the boundary item index for the first n items in reading order.
func farEdge(latest bool, n int) int {
	if latest {
		return n - 1
	}
	return n
}

// takePage counts up to limit items in reading order, extending past tool results belonging to the boundary tool call.
func takePage(results []bool, latest bool, limit int) int {
	taken := min(limit, len(results))
	for taken < len(results) && results[farEdge(latest, taken)] {
		taken++
	}
	return taken
}

// cutPage halves taken at a tool-run boundary when possible so tool results stay paired with their calls.
func cutPage(results []bool, latest bool, taken int) int {
	keep := max(1, taken/2)
	for keep > 1 && results[farEdge(latest, keep)] {
		keep--
	}
	return keep
}

// fitPage halves the item count until the projected response fits within storedBytes, truncating an oversized single item.
func fitPage(project func(taken int) ([]*sessionsv1.Message, error), results []bool, latest bool, taken int) ([]*sessionsv1.Message, int, error) {
	for {
		projected, err := project(taken)
		if err != nil {
			return nil, 0, err
		}
		if proto.Size(&sessionsv1.StoredResponse{Messages: projected}) <= storedBytes {
			return projected, taken, nil
		}
		if taken <= 1 {
			budget := storedBytes/max(1, len(projected)) - 2
			out := make([]*sessionsv1.Message, len(projected))
			for i, m := range projected {
				out[i] = bounded(m, budget)
			}
			return out, taken, nil
		}
		taken = cutPage(results, latest, taken)
	}
}

// bounded truncates an oversized message row to fit within budget bytes while preserving identity fields, full byte/char counts, and Truncated=true.
func bounded(m *sessionsv1.Message, budget int) *sessionsv1.Message {
	runes := []rune(m.GetText())
	kept := &sessionsv1.Message{Id: m.GetId(), Role: m.GetRole(), Time: m.GetTime(), Display: m.GetDisplay(), ToolName: m.GetToolName(),
		ToolCallId: m.GetToolCallId(), Summary: m.GetSummary(), CompactedMessages: m.GetCompactedMessages(), Truncated: true,
		ContentBytes: int64(len(m.GetText())), ContentChars: int64(len(runes))}
	for chars := len(runes); ; chars /= 2 {
		kept.Text = string(runes[:chars])
		if proto.Size(kept) <= budget || chars == 0 {
			return kept
		}
	}
}

// callContext prepends a hidden assistant row containing originating tool calls for results on the page without them.
func callContext(ctx context.Context, store sessions.Store, shown []*sessionsv1.Message, segments []string) ([]*sessionsv1.Message, error) {
	seen := map[string]bool{}
	type result struct {
		row int64
		uid string
	}
	wanted := map[string]result{}
	var order []string
	for _, m := range shown {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			for _, call := range m.GetToolCalls() {
				seen[call.GetId()] = true
			}
		case sessionsv1.Role_ROLE_TOOL:
			id := m.GetToolCallId()
			if _, asked := wanted[id]; id != "" && !seen[id] && !asked {
				wanted[id] = result{row: m.GetId(), uid: m.GetToolCallUid()}
				order = append(order, id)
			}
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	var below int64
	for _, id := range order {
		below = max(below, wanted[id].row)
	}
	found, err := store.CallsBefore(ctx, segments, below, 0)
	if err != nil {
		return nil, err
	}
	paired := map[string]bool{}
	var calls []*sessionsv1.ToolCall
	for _, listed := range found {
		for _, id := range order {
			if paired[id] {
				continue
			}
			if call := pairedCall(listed, id, wanted[id].uid); call != nil {
				paired[id], calls = true, append(calls, call)
			}
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Display: contextDisplay, ToolCalls: calls}}, nil
}

// pairedCall matches a tool result against calls by UID if present, falling back to the last call with a matching ID spelling.
func pairedCall(calls []*sessionsv1.ToolCall, id, uid string) *sessionsv1.ToolCall {
	asked := spellings(id)
	var matched []*sessionsv1.ToolCall
	for _, call := range calls {
		if slices.ContainsFunc(spellings(call.GetId()), func(spelling string) bool { return slices.Contains(asked, spelling) }) {
			matched = append(matched, call)
		}
	}
	if uid != "" {
		if at := slices.IndexFunc(matched, func(call *sessionsv1.ToolCall) bool { return call.GetUid() == uid }); at >= 0 {
			return matched[at]
		}
		return nil
	}
	if len(matched) == 0 {
		return nil
	}
	return matched[len(matched)-1]
}

// spellings returns trimmed tool call ID variants by splitting call|item bridge pairs.
func spellings(id string) []string {
	var out []string
	for _, spelling := range append([]string{id}, strings.Split(id, "|")...) {
		if spelling = strings.TrimSpace(spelling); spelling != "" && !slices.Contains(out, spelling) {
			out = append(out, spelling)
		}
	}
	return out
}
