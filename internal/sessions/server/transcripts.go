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
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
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
	// A session the search keeps to is named as the other verbs name one, and a name that matches no session of the profile stays as it
	// was, so it matches nothing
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
	return &sessionsv1.SearchResponse{Hits: hits, Profile: profile}, nil
}

// scopedID returns the id of the session of the profile that ref names as Resolve reads it: its id, a unique start of it or its title. A
// ref that names no session of the profile is returned as it is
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
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	id := request.GetSessionId()
	if id == "" {
		// Each session in the profile reads the raised prompt count on its next turn and builds its prompt again, so no keeper refresh is
		// needed here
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
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	request = proto.Clone(request).(*sessionsv1.RepairPromptsRequest)
	request.Profile = profile
	if id := request.GetSessionId(); id != "" {
		session, err := s.resolved(ctx, store, profile, id)
		if err != nil {
			return nil, err
		}
		request.SessionId = session.GetId()
	}
	response, err := store.RepairPrompts(ctx, request, func(tools []string) []string { return s.guidance(ctx, cfg, tools) })
	return response, failure(err)
}

// guidance returns the system prompt sections that the tools add for the profile: each section in a prompt built with the tools that a
// prompt built without them lacks. It returns nil when either prompt fails to build.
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

// Page reads one page of the transcript of a session of the profile, from the session a resume of it loads: the view the request names,
// active when it names none, paged by limit, offset, the newest end, a row id or a cursor, across the compression lineage when it asks,
// with long tool results cut to their previews when it gives a preview length. The cursor of the page before it comes back when a page
// from the newest end left older messages.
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
			return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "view", "The view must be active, display or all."))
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
	// The store fills the reactions of every message of the page
	page, err := store.Page(ctx, target, read)
	if err != nil {
		return nil, failure(err)
	}
	out := &sessionsv1.PageResponse{Messages: s.displayed(s.config.In(profile), page.Messages), HasMore: page.More}
	if page.Next != nil {
		out.NextCursor = page.Next.Encode()
	}
	return out, nil
}

// Visible returns what a reader of the profile of cfg sees of a note a model wrote between steps, or of a reply that holds one: the text
// without its reasoning blocks and the space around it, without the recalled memory it repeats, its secrets masked as a kept reply masks
// them. Nothing is left of a text that held no more than those
func Visible(cfg *config.Config) func(text string) string {
	return func(text string) string {
		return terminal.RedactReply(cfg, memory.Unfenced(strings.TrimSpace(transport.StripReasoning(text))))
	}
}

// Projection returns what a read of a transcript with the settings of cfg makes of each message, as sessions.Project makes it: the notes a
// model wrote between steps shown apart from its reasoning when the sessions registry says the transcripts of the profile show them, each as
// Visible shows it, and shown nowhere when it does not or there is no registry
func Projection(cfg *config.Config, stores *sessions.Registry) func(*sessionsv1.Message) *sessionsv1.Message {
	enabled, visible := stores != nil && stores.Commentary(cfg), Visible(cfg)
	return func(m *sessionsv1.Message) *sessionsv1.Message {
		return sessions.Project(m, enabled, visible)
	}
}

// projection returns the Projection of a read with the settings of cfg through the sessions host of the service
func (s *service) projection(cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	var stores *sessions.Registry
	if s.sessions != nil {
		stores = &s.sessions.Registry
	}
	return Projection(cfg, stores)
}

// shown returns what a reader of the profile of cfg is shown of one message of a transcript: the message as Projection makes it, with
// hidden tool call arguments redacted
func (s *service) shown(cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	project := s.projection(cfg)
	return func(m *sessionsv1.Message) *sessionsv1.Message {
		return s.showMessage(cfg, project(m))
	}
}

// displayed returns the messages of a transcript as a reader of the profile of cfg is shown them, each as shown makes it
func (s *service) displayed(cfg *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if len(messages) == 0 {
		return messages
	}
	project := s.projection(cfg)
	out := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		out[i] = project(m)
	}
	return s.showMessages(cfg, out)
}

// Expand returns one shown message of a session of the profile with its whole content, read in the session a resume of it loads, or in
// that session's resume lineage when the request asks. The message is unset when the transcript does not show it, such as a rewound
// message, one only the model reads or one of another conversation.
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
	// The store fills the reactions of the message
	message, err := store.Expand(ctx, target, request.GetMessage(), request.GetLineage())
	if err != nil {
		return nil, failure(err)
	}
	if message == nil {
		return &sessionsv1.ExpandResponse{}, nil
	}
	return &sessionsv1.ExpandResponse{Message: s.shown(s.config.In(profile))(message)}, nil
}

// Timeline lists the prompts a person sent in a session of the profile and its compression lineage, read from the session a resume of it
// loads: at most limit prompts after the slot after, TimelineLimit when the request names no limit.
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

// Jump returns the page of shown messages that starts at one human prompt of a session of the profile, read from the session a resume of it
// loads: at most limit messages, JumpLimit when the request names no limit, with long tool results cut to their previews when the request
// gives a preview length. Found is false when the message is not a shown prompt of the conversation.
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
	// The store fills the reactions of every message of the page
	page, err := store.Jump(ctx, target, request.GetMessage(), limit, previews)
	if err != nil {
		return nil, failure(err)
	}
	if page == nil {
		return &sessionsv1.JumpResponse{}, nil
	}
	out := &sessionsv1.JumpResponse{Found: true, Messages: s.displayed(s.config.In(profile), page.Messages), HasOlder: page.Older, HasNewer: page.Newer, Message: page.Message,
		Limit: int32(page.Limit), Returned: int32(page.Returned), Offset: int32(page.Offset), Total: int32(page.Total)}
	if page.Next != nil {
		out.NextCursor = page.Next.Encode()
	}
	return out, nil
}

// Previews returns what a read of a transcript that asks for previews of chars characters cuts, from the preview declarations of the tools
// of the registry that the profile gets: a tool that declares Whole goes to Whole, and any other goes to Long when it declares Long and adds
// an envelope when it declares body or scalar keys. A tool that runs commands goes to Commands as well. A tool of another profile is left
// out, and a name that several tools declare is listed once in each list. A nil registry gives previews that cut every long result as
// text.
func Previews(registry *tools.Registry, profile string, chars int) *sessions.Previews {
	previews := &sessions.Previews{Chars: chars}
	if registry == nil {
		return previews
	}
	for _, def := range registry.Tools() {
		if def.Name == "" || (def.Profile != "" && def.Profile != profile) {
			continue
		}
		// A tool that runs commands may deliver a message to another agent on the command line, whose result then stays whole
		if def.Runs == tools.RunsCommands && !slices.Contains(previews.Commands, def.Name) {
			previews.Commands = append(previews.Commands, def.Name)
		}
		// A result that is never cut needs no envelope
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

// ReadTarget returns the session whose rows a read of the transcript of the session id of the profile reads: the current transcript of its
// creation receipt, as a restore of the receipt would commit it, when it has one, and otherwise the session a resume of it loads. The session,
// the target and, for a receipt, every segment of the target's resume lineage must be sessions of the profile; anything else is not found.
// A receipt that names another session or no transcript fails with a storage_unavailable refusal.
func ReadTarget(ctx context.Context, store sessions.Store, profile, id string) (string, error) {
	return readTarget(ctx, store, profile, id, true)
}

// readTarget is ReadTarget, which takes for a session without a receipt the session a resume loads when resume is set, and otherwise the
// session that holds its conversation now: the tip of its compression chain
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
			return "", failure(fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "The creation receipt of the session names another session."))
		}
		restored, err := store.Bindings().Restorable(ctx, receipt)
		if err != nil {
			return "", failure(err)
		}
		target := restored.Target()
		if target == "" {
			return "", failure(fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "The creation receipt of the session names no transcript."))
		}
		// A receipt never leads a read into the transcript of another profile, nor into one the store lost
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

// ofProfile checks that the store has the session and that it belongs to the profile, and answers not found otherwise, the same for both,
// so a read never learns of a session of another profile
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

// Stored reads one page of the stored transcript of a session of the requested profile, or of the profile in use, as StoredPage reads it.
func (s *service) Stored(ctx context.Context, request *sessionsv1.StoredRequest) (*sessionsv1.StoredResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return StoredPage(ctx, store, cfg, request, s.shown(cfg))
}

// StoredPage reads one page of the stored transcript of a session of the profile of cfg without attaching to it, the way upstream's
// session.transcript reads one: no agent is built, no viewer joins and nothing is written. Its rows are the shown messages of the session
// that holds the conversation now, or of its whole resume lineage while that lineage is within the resume limit, each compaction handoff a
// shown message holds as a row of its own just before it, a summary that no shown message follows yet as such a row at the newest end, and
// before them, when tool results on the page answer calls of an earlier page,
// one hidden agent row with those calls. A page holds at most limit rows, handoff rows included, plus the tool results that stay with their
// call, and at most two MiB, cutting a single row that is larger alone to its identity and the head of its text, marked truncated. Images
// keep their type and drop their bytes, which Expand reads, unless the request asks for them inline. Latest pages back from the newest
// message and gives no cursor past the oldest page. Otherwise the read polls forward from the oldest message and always gives a cursor, so a reader that caught up keeps polling from
// it, and it continues only while nothing but appends happened since; any other change restarts the read from the first page. A cursor of
// another session or the other direction is refused. Revision is the transcript revision of the conversation with the tally of its
// reactions, as the page saw it. The resume limit is the one cfg sets. Each row is on the page as shown makes it, before the page is
// measured, and as it is stored when shown is nil.
func StoredPage(ctx context.Context, store sessions.Store, cfg *config.Config, request *sessionsv1.StoredRequest,
	shown func(*sessionsv1.Message) *sessionsv1.Message) (*sessionsv1.StoredResponse, error) {
	id := request.GetId()
	if id == "" {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "id", "A transcript read names the session it reads."))
	}
	limit := int(request.GetLimit())
	if limit == 0 {
		limit = storedLimit
	}
	if limit < 1 || limit > storedRows {
		return nil, failure(fault.Refuse(fault.ReasonInvalidParams, "limit", "A page holds 1 to 500 rows."))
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

// The bounds of a stored transcript page: the most rows a page holds and the number it holds when the request names none, the most bytes
// of messages it carries, and the tool results a page keeps with their call beyond its rows. The cursor of a page is the version word,
// at most 1024 characters, and a page whose read the store could not hold to one state is read four times at most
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

// The display kinds of the rows a stored read makes itself: a compaction handoff, and the agent row that carries the calls of tool results
// whose calls are on an earlier page, which no transcript shows
const (
	handoffDisplay = "compaction"
	contextDisplay = "hidden"
)

// storedKey places a shown message for a stored read: where the read orders it and the id of the first stored row of its message, which no
// compaction or rotation moves. A key with sent set names a message whose group of handoffs and the message itself was cut between two
// pages: oldest first the items of the group already sent, newest first the items still to send. The next page reads from that message
// again. A key with position 0 names a compaction row that no message held when the page was read, by the id of its summary
type storedKey struct {
	position, durable, sent int64
}

// storedCursor is what the cursor of a stored read holds besides the session and the order it was given out for: the key of the page edge,
// nil at the start of an empty transcript, and whether the page read the whole lineage. A cursor read oldest first also holds the segment
// it read, the highest row id its pages read and the counts that tell an append from any other change. One read newest first holds the
// segment only when it read that segment alone
type storedCursor struct {
	key     *storedKey
	segment string
	through int64
	state   *sessions.CursorState
	whole   bool
}

// encode returns the token of the cursor of the session and order: the base64url text without padding of the JSON array of the version
// word, the session, the order, the key as an array of two or three numbers or an empty array, the segment, the highest row id, the three
// counts and the scope, with null for a part the cursor does not hold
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
	// Numbers, strings, a boolean and null always encode
	raw, _ := json.Marshal([]any{storedTag, id, order, key, segment, through, state, c.whole})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeStored returns the cursor that the token holds for a read of the session in the order. Every token it can't take fails with the
// same invalid_params refusal: one longer than 1024 characters, text that is not base64url or not a JSON array of eight parts, another
// version word, session or order, a key part or count that is not a whole number from 0 to the largest int64, a key that is not two or three
// numbers, or none for a cursor read oldest first, a sent count of 0, a scope that is not true or false, a cursor read oldest first without
// its segment, highest row id or three counts, and one read newest first that holds a row id or counts, or a segment while it read the whole
// lineage
func decodeStored(token, id, order string) (storedCursor, error) {
	invalid := fault.Refuse(fault.ReasonInvalidParams, "cursor", "The page cursor is not one this store gave out.")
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

// jsonNull reports whether the JSON value is null
func jsonNull(value json.RawMessage) bool {
	return strings.TrimSpace(string(value)) == "null"
}

// jsonText returns the JSON value as a string, and false when it is not a JSON string
func jsonText(value json.RawMessage) (string, bool) {
	var text string
	if jsonNull(value) || json.Unmarshal(value, &text) != nil {
		return "", false
	}
	return text, true
}

// jsonCount returns the JSON value as a whole number from 0 to the largest int64, and false for any other value: a fraction, an exponent,
// a negative number, a number past the int64 range or a value of another type
func jsonCount(value json.RawMessage) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64)
	return n, err == nil && n >= 0
}

// jsonCounts returns the JSON value as a list of numbers that jsonCount takes, and false when it is not a JSON array of them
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

// storedRead is one stored transcript read: the session that holds the conversation now, the segments its transcript shows, the reading
// order, the rows a page holds and the resume limit that decides whether the whole lineage is read
type storedRead struct {
	store   sessions.Store
	target  string
	lineage []string
	latest  bool
	limit   int
	guard   int64
	// Whether images keep their bytes on the page
	inline bool
	// What a reader is shown of each row of a page, nil for the row as it is stored
	shown func(*sessionsv1.Message) *sessionsv1.Message
}

// storedResult is one page with the cursor for the next, whether rows remain past it in reading order, whether the read started again
// without the cursor it was given, and the transcript revision it saw
type storedResult struct {
	messages []*sessionsv1.Message
	next     storedCursor
	more     bool
	reset    bool
	revision int64
}

// poll reads one page in one state of the store: the scope, the cursor check, the page and the counts the next cursor stores. Newest first
// the page reads back from the message the cursor names wherever a compaction moved it, and a cursor of one segment starts again once a
// rotation replaced that segment. Oldest first the page continues after the cursor only while its segment and counts still hold, and starts
// again otherwise. Either order starts again when the scope is not the cursor's. A page whose state did not hold is read again. A store
// that holds no read transaction saw a write land during the read, and when it saw one again on a later try no page is proven: newest first
// keeps the last page read, and oldest first starts again with counts no transcript has, so the next poll starts again too and no change is
// missed or sent twice. A read transaction that ended early on every try fails with a storage_unavailable refusal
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
	return storedResult{}, fault.Refuse(fault.ReasonStorageUnavailable, "", "The read of the stored messages kept ending early, so no page "+
		"was read. Read again.")
}

// scope reports whether the read shows the whole lineage: a lineage of more than one segment whose shown messages are within the resume
// limit. Past that limit, and for one segment, only the session that holds the conversation now is paged, as a resume past it shows only
// live rows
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

// read reads one page in the scope whole with the cursor held, nil for none. A cursor given out in the other scope holds nothing
func (r *storedRead) read(ctx context.Context, held *storedCursor, whole bool) (storedResult, error) {
	if held != nil && held.whole != whole {
		held = nil
	}
	if r.latest {
		// A key of one segment names a slot of that segment, so a rotation since starts the read again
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
		// The revision is read over the lineage through the highest row id the page read, as a poll forward reads it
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

// storedPage is one page of rows in display order, the key the next page reads from, nil past the oldest page of a read newest first, the
// highest stored row id the page read, and whether rows remain past it in reading order
type storedPage struct {
	messages []*sessionsv1.Message
	key      *storedKey
	through  int64
	more     bool
}

// storedItem is one row a window can put on a page: a handoff a message holds, slot below the number of its handoffs, or the message
// itself, slot equal to that number
type storedItem struct {
	index, slot int
}

// storedHandoff is a compaction handoff as a row of its own, with the count of compacted messages its recovery footer names, 0 for none
type storedHandoff struct {
	row       *sessionsv1.Message
	compacted int
}

// page reads one page past after, from it again when its key holds a sent count: at most limit rows in reading order, handoff rows
// included, plus the tool results that stay with the call at the far edge, halved from the far edge until the page fits its bytes. Every
// window row is a row of the page, so a window that holds rows always gives a page that holds rows
func (r *storedRead) page(ctx context.Context, after *storedKey, whole bool) (storedPage, error) {
	w, err := r.window(ctx, after, r.limit+storedRun, whole)
	if err != nil {
		return storedPage{}, err
	}
	handoffs, alone, err := r.handoffs(ctx, w, after)
	if err != nil {
		return storedPage{}, err
	}
	// A compaction row that no message holds is an entry of its own at the newest end of the window, keyed by its summary with no place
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
	// Newest first a page past the oldest gives no key. Oldest first the key is the edge, or where the read started, so a reader that
	// caught up keeps a cursor to poll from
	switch {
	case r.latest && w.beyond:
		out.key = w.edge
	case !r.latest:
		out.key = cmp.Or(w.edge, after)
	}
	out.more = w.beyond
	return out, nil
}

// storedWindow is what one read puts in reach of a page: the shown messages in display order with their keys, whether messages remain past
// them in reading order, the key of the last message read in reading order, the segments read, and earlier, which returns the handoff
// occurrences among candidates that a message before the window holds
type storedWindow struct {
	rows     []*sessionsv1.Message
	keys     []storedKey
	beyond   bool
	edge     *storedKey
	segments []string
	earlier  func(ctx context.Context, candidates []*sessionsv1.Message) (map[sessions.Handoff]bool, error)
	// The window index, below 0 before the window, of the first message of the read past the summary with the id, which stands alone after
	// its segment's last shown row, and false while no message is past it. Nil for a read of one segment, where no message ever is
	holder func(id int64) (int, bool)
}

// window reads up to count shown messages past after in reading order, from it when its key holds a sent count: across the whole lineage
// when whole, else on the display index of the session that holds the conversation now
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
	// Each image keeps its type and drops its bytes, so the page stays small and Expand reads the whole message
	for _, m := range w.rows {
		for _, media := range m.GetMedia() {
			media.Data = nil
		}
	}
	return w, nil
}

// lineageWindow reads a lineage whole, each shown message once across its segments as a resume shows it, keyed by its durable id. The window
// starts next to the message the cursor names, wherever a compaction moved it since, and else next to the first durable id past the
// cursor's in reading order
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

// segmentWindow reads one keyset page of the session that holds the conversation now on its display index, in one read of the store,
// starting at the slot where the message the cursor names shows now. The rows before the page that hold handoffs are found by their slot
func (r *storedRead) segmentWindow(ctx context.Context, after *storedKey, count int) (storedWindow, error) {
	var from *sessions.PageKey
	if after != nil {
		// The key of a compaction row that no message held has no place, and its summary's id stands for one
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
		// Oldest first an empty page lies past every shown message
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

// handoffs returns, for each row of the window, the compaction handoffs shown just before it: one for each handoff stored on the row or on
// an earlier copy of its message, and first each summary standing alone after its segment's last shown row that the row is the first
// message of the read past. Each handoff shows once in the whole transcript, before the first row that holds it, wherever the page starts,
// so one that a row before the window holds is left out. It also returns, in display order, the compaction rows of the summaries standing
// alone that no message of the read is past yet, which stand at the newest end after the window's rows: oldest first those past the cursor
// once the window reaches the newest end, and newest first all of them from the newest end, or those before the summary the cursor names
// at its place, which stand there still when a message that landed since is past them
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
	// Each summary standing alone goes before the window row it stands before, or past the window's rows while no message is past it. The
	// ones the cursor's pages sent already only keep a summary with the same text off the page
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
	// Newest first the summaries before the one the cursor names in its session stand at its place, whether or not a message is past them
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

// handoffOf returns the occurrence of a stored handoff: its uid and its stored text, which every copy of it keeps
func handoffOf(m *sessionsv1.Message) sessions.Handoff {
	return sessions.Handoff{UID: m.GetUid(), Text: m.GetText()}
}

// occurrences returns the occurrences of the stored messages that are compaction handoffs
func occurrences(messages []*sessionsv1.Message) map[sessions.Handoff]bool {
	out := map[sessions.Handoff]bool{}
	for _, m := range messages {
		if _, _, ok := compactionSummary(m); ok {
			out[handoffOf(m)] = true
		}
	}
	return out
}

// handoffRow returns the row a page shows for a stored compaction handoff: a system row of display kind compaction with the summary a
// reader sees, the stored row's id, its time when it has one, the uids of the messages it summarized and the count its footer names
func handoffRow(m *sessionsv1.Message, summary string, compacted int) *sessionsv1.Message {
	row := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: summary, Id: m.GetId(), Summary: true, Display: handoffDisplay,
		Absorbed: slices.Clone(m.GetAbsorbed()), CompactedMessages: int32(min(compacted, math.MaxInt32))}
	if at := m.GetTime(); at != nil && at.AsTime().After(time.Unix(0, 0)) {
		row.Time = at
	}
	return row
}

var (
	// compactedCount finds the count the recovery footer names, a number that may group its digits with commas
	compactedCount = regexp.MustCompile(`The ([0-9][0-9,]*) compacted messages? remains? fully preserved`)
	// blankRuns finds three or more line breaks in a row
	blankRuns = regexp.MustCompile(`\n{3,}`)
)

// compactionSummary returns what a compaction handoff tells a reader, and false for any other message: the summary as the compressor wrote
// it, without the opening and end marker written for the model, the content of the message the handoff was merged into, the quoted user
// messages, the recovery footer and the ranking line, and the count of compacted messages the footer names, 0 when it names none. The count
// is read from the footer alone once the quoted messages are cut, so a quoted message that spells out a count never stands for it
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
	if found := compactedCount.FindAllStringSubmatch(footer, -1); len(found) > 0 {
		count, _ = strconv.Atoi(strings.ReplaceAll(found[len(found)-1][1], ",", ""))
	}
	lines := strings.Split(text, "\n")
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.TrimSpace(line) == contexts.HistoricalOnly })
	return strings.TrimSpace(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")), count, true
}

// summaryBody returns the body of a summary handoff: past the content of the message it was merged into, without the opening of a handoff,
// or failing that the bare compaction mark, and up to the end marker, wherever that sits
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

// storedItems returns what the window can put on a page, in reading order. A message's group is one item for each handoff shown before it
// and one for the message, in reading order. When the cursor's key holds a sent count and the window starts at the message it names, the
// items of that group already sent are left out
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
			// The items still to send are the last sent of the group, counted as a slice from its end counts
			start := len(first) - sent
			if start < 0 {
				start += len(first)
			}
			groups[0] = first[max(0, start):]
		} else {
			groups[0] = first[min(sent, len(first)):]
		}
	}
	// Oldest first past a compaction row that no message held, the message that holds it since leads with it and the summaries before it,
	// which the cursor's pages sent already, so they count as sent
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

// sentOf returns the sent count of the key a page that ends at item gives out. Oldest first it counts the items of the group up to and
// with item, newest first the items left after it, the older handoffs, which a later compaction that wraps the message again never shifts.
// It returns 0 when item ends its group
func sentOf(handoffs [][]storedHandoff, latest bool, item storedItem) int64 {
	if latest {
		return int64(item.slot)
	}
	if item.slot == len(handoffs[item.index]) {
		return 0
	}
	return int64(item.slot + 1)
}

// farEdge returns the index of the item at the far edge of the first n items: the last of them newest first, else the one after them
func farEdge(latest bool, n int) int {
	if latest {
		return n - 1
	}
	return n
}

// takePage returns how many items a page keeps: limit from the reading end, plus the tool results that belong with the call at its far edge.
// Oldest first those are the results after it, newest first the results back to the call itself. results tells for each item in reading
// order whether it is a tool result
func takePage(results []bool, latest bool, limit int) int {
	taken := min(limit, len(results))
	for taken < len(results) && results[farEdge(latest, taken)] {
		taken++
	}
	return taken
}

// cutPage returns half of a page of taken items, kept from the reading end, at a boundary of a tool run when there is one: the items dropped
// never start with a tool result whose call stays oldest first, and the items kept never end with one whose call goes newest first
func cutPage(results []bool, latest bool, taken int) int {
	keep := max(1, taken/2)
	for keep > 1 && results[farEdge(latest, keep)] {
		keep--
	}
	return keep
}

// fitPage returns the rows of the first taken items and how many items they hold, halving the page from its far edge until it fits the
// bytes of a page. A single item still over it has each of its rows cut to an equal share of those bytes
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

// bounded returns what survives of a row too large for a page on its own: who said it, when, its id, display kind, tool, call id, whether
// it is a summary and the count of compacted messages a handoff row names, and as much of the head of its text as fits budget bytes, halving
// it until it does. It is marked truncated with the size of its whole text, which Expand reads, and every other field is dropped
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

// callContext returns, for the tool results among shown whose call is not before them on the page, one hidden agent row that carries those
// calls, placed first so a reader labels each result by its call, and nothing when every result has its call on the page. Each result is
// paired with its own call: the one whose uid it carries, else the nearest earlier call with its id, read from the nearest agent rows with
// calls before the newest such result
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

// pairedCall returns the call of one stored row that a result with the call id and uid answers: the call with that uid among the calls
// whose id the result names, and for a result without a uid the last of those calls. It returns nil when no call matches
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

// spellings returns every spelling of a tool call id that a call and its result pair by: the whole id trimmed and each part between its |
// marks trimmed, since a bridge writes the pairing id and the response item id of one call as call|item, without empty spellings
func spellings(id string) []string {
	var out []string
	for _, spelling := range append([]string{id}, strings.Split(id, "|")...) {
		if spelling = strings.TrimSpace(spelling); spelling != "" && !slices.Contains(out, spelling) {
			out = append(out, spelling)
		}
	}
	return out
}
