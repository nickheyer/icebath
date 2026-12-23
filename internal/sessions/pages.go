package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Pages provides paginated, user-facing transcript reads. A shown message selects the row with the greatest (active, id) per
// message_uid among visible (non-model-only, active or compaction-folded) rows, ordered by stable slot COALESCE(display_slot, id).
type Pages interface {
	// Page returns a chronological page selected by read. Display pages shown messages, Model active rows, and All every row.
	// With read.Lineage, spans the compression lineage root-first deduplicated across segments. Returns More and Next cursor for Latest
	// reads. Fails with invalid_params if read.Check fails or read.Before belongs to another conversation.
	Page(ctx context.Context, id string, read Read) (Page, error)
	// Expand returns a single shown message from id (or its resume lineage if lineage is true) with full untruncated content, or nil if
	// missing, rewound, model-only, or in another conversation.
	Expand(ctx context.Context, id string, message int64, lineage bool) (*sessionsv1.Message, error)
	// Generations returns all shown messages across lineage root-first for id, deduplicated and excluding messages with removed newest rows,
	// read in a single transaction.
	Generations(ctx context.Context, id string, lineage []string) ([]Paged, error)
	// SegmentPage returns a keyset page of shown messages for one segment in a single transaction, starting at after's current slot
	// (or newest/oldest end if nil) and returning up to count slots in reading order.
	SegmentPage(ctx context.Context, id string, latest bool, after *PageKey, count int, inclusive bool) (SegmentPage, error)
	// HandoffRows returns candidate compaction handoff rows for each ID in shown across segments, including standalone model-only
	// summaries preceding each message and earlier stored copies sharing its message_uid. Key 0 maps standalone summaries at the end of
	// each segment with no subsequent shown message.
	HandoffRows(ctx context.Context, shown []int64, segments []string) (map[int64][]*sessionsv1.Message, error)
	// HandoffsBefore returns stored copies of handoffs attached to shown messages of id at slots below before, in ID order.
	HandoffsBefore(ctx context.Context, id string, before int64, handoffs []Handoff) ([]*sessionsv1.Message, error)
	// CallsBefore returns tool calls (with UIDs) from the newest limit tool-calling assistant rows across segments with ID below before,
	// ordered nearest first.
	CallsBefore(ctx context.Context, segments []string, before int64, limit int) ([][]*sessionsv1.ToolCall, error)
	// CursorState returns live, inactive, and revision counts across lineage (or id alone if lineage is empty) for cursor validation.
	CursorState(ctx context.Context, id string, through int64, lineage []string) (CursorState, error)
}

// Timelines reads human prompts in a conversation and message pages starting at a prompt.
type Timelines interface {
	// Timeline returns up to limit human prompts from id and its compression lineage in display order after slot after, read from one
	// snapshot. Excludes synthetic notices, summaries, and empty steer rows. Fails with invalid_params if limit or after is out of range.
	Timeline(ctx context.Context, id string, limit int, after int64) (Timeline, error)
	// Jump returns up to limit shown messages starting at prompt message along with its offset among shown messages in the lineage.
	// Returns nil if message is not a shown prompt. Truncates long tool results according to previews.
	Jump(ctx context.Context, id string, message int64, limit int, previews *Previews) (*PromptPage, error)
}

const (
	// TimelineLimit is the default and maximum page size for Timeline.
	TimelineLimit = 500
	// JumpLimit is the default and maximum page size for Jump.
	JumpLimit = 120
	// PromptPreview is the maximum character length of a timeline prompt preview.
	PromptPreview = 120
	// CallsLimit is the default assistant row count returned by CallsBefore.
	CallsLimit = 16
)

// Word returns the wire name for v ("active", "display", or "all"), or empty if invalid.
func (v View) Word() string {
	switch v {
	case Model:
		return "active"
	case Display:
		return "display"
	case All:
		return "all"
	}
	return ""
}

// ViewOf parses a wire view name into its View value.
func ViewOf(word string) (View, bool) {
	for _, v := range []View{Model, Display, All} {
		if v.Word() == word {
			return v, true
		}
	}
	return Model, false
}

// Previews configures in-store truncation of long tool results to Chars characters. Results for Whole tools, unnamed tools, media
// references, structured content, or Commands calls that messaged another agent stay untruncated. Long tools are truncated even when
// followed by media. Envelopes truncate individual JSON body keys while preserving error and short scalar keys.
type Previews struct {
	Chars int
	// Whole lists tools with untruncated results. Long lists tools always truncated even when media follows.
	Whole, Long []string
	// Commands lists command-running tools with untruncated inter-agent messaging results.
	Commands  []string
	Envelopes []Envelope
}

// Envelope maps tool names to JSON body keys (truncated) and scalar keys (kept up to 256 characters).
type Envelope struct {
	Tools, Bodies, Scalars []string
}

// Check rejects non-positive preview lengths.
func (p *Previews) Check() error {
	if p.Chars <= 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "tool_preview_chars", "The tool preview length must be a positive number.")
	}
	return nil
}

const (
	cursorVersion = "m1"
	cursorChars   = 512
	cursorTag     = 32
)

// Cursor identifies the oldest message on a Latest page for backward pagination. Position is the ordering key (slot, durable ID, or row
// ID), Durable is the message's first stored row ID, and Tag is the lineage root's LineageTag.
type Cursor struct {
	Position, Durable int64
	View              View
	Tag               string
}

// LineageTag returns the first 32 lowercase hex characters of id's SHA-256 digest.
func LineageTag(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:cursorTag]
}

// CursorFor constructs a Cursor for a message in the lineage rooted at root.
func CursorFor(position, durable int64, view View, root string) Cursor {
	return Cursor{Position: position, Durable: durable, View: view, Tag: LineageTag(root)}
}

// Cursor.Of reports whether c belongs to a lineage containing any ID in ids.
func (c Cursor) Of(ids []string) bool {
	for _, id := range ids {
		if LineageTag(id) == c.Tag {
			return true
		}
	}
	return false
}

// Encode serializes c as an unpadded base64url JSON array ["m1", position, durable, view, tag].
func (c Cursor) Encode() string {
	raw, _ := json.Marshal([]any{cursorVersion, c.Position, c.Durable, c.View.Word(), c.Tag})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeCursor parses a cursor token produced by Encode, returning an invalid_params refusal on any malformed or out-of-range input.
func DecodeCursor(token string) (Cursor, error) {
	invalid := fault.Refuse(fault.ReasonInvalidParams, "cursor", "Invalid page cursor.")
	if token == "" || len(token) > cursorChars {
		return Cursor{}, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	if err != nil || !utf8.Valid(raw) {
		return Cursor{}, invalid
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) != 5 {
		return Cursor{}, invalid
	}
	var version, word, tag string
	if json.Unmarshal(parts[0], &version) != nil || json.Unmarshal(parts[3], &word) != nil || json.Unmarshal(parts[4], &tag) != nil {
		return Cursor{}, invalid
	}
	position, err := strconv.ParseInt(strings.TrimSpace(string(parts[1])), 10, 64)
	if err != nil {
		return Cursor{}, invalid
	}
	durable, err := strconv.ParseInt(strings.TrimSpace(string(parts[2])), 10, 64)
	if err != nil {
		return Cursor{}, invalid
	}
	view, known := ViewOf(word)
	cursor := Cursor{Position: position, Durable: durable, View: view, Tag: tag}
	if version != cursorVersion || !known || !cursor.valid() {
		return Cursor{}, invalid
	}
	return cursor, nil
}

// valid reports whether position and durable ID are positive, view is known, and tag is 32 lowercase hex characters.
func (c Cursor) valid() bool {
	if c.Position < 1 || c.Durable < 1 || c.View.Word() == "" || len(c.Tag) != cursorTag {
		return false
	}
	for _, r := range c.Tag {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Read configures a Page query: View selects rows, Limit/Offset/Latest/After/Before control pagination, Lineage spans root-to-tip, and
// Previews optionally truncates long tool results.
type Read struct {
	View    View
	Limit   *int
	Offset  int
	Latest  bool
	After   int64
	Before  *Cursor
	Lineage bool
	// Previews leaves all tool results untruncated when nil.
	Previews *Previews
}

// Check validates Read parameters and returns an invalid_params refusal for incompatible options.
func (r Read) Check() error {
	if r.After != 0 {
		switch {
		case r.Latest || r.Offset != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "Cannot combine 'after' with 'latest' or 'offset'.")
		case r.View == Display:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "Display view pages by offset, not 'after'.")
		case r.Lineage:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "Lineage queries page by offset, not 'after'.")
		}
	}
	if r.Before != nil {
		switch {
		case !r.Before.valid():
			return fault.Refuse(fault.ReasonInvalidParams, "before", "Invalid page cursor.")
		case r.Offset != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "Cannot combine 'before' cursor with 'offset'.")
		case r.After != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "Cannot combine 'before' cursor with 'after'.")
		case !r.Latest:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "Pagination with 'before' requires 'latest'.")
		case r.Before.View != r.View:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "Page cursor belongs to a different view.")
		}
	}
	if r.Previews != nil {
		return r.Previews.Check()
	}
	return nil
}

// Page contains a chronological transcript page, a More flag for remaining rows, and an optional Next cursor for backward paging.
type Page struct {
	Messages []*sessionsv1.Message
	More     bool
	Next     *Cursor
}

// PageKey identifies a shown message position (slot on a segment page or durable ID on a lineage read) and its first stored row ID.
type PageKey struct {
	Position, Durable int64
}

// Paged pairs a shown message with its PageKey.
type Paged struct {
	Message *sessionsv1.Message
	Key     PageKey
}

// SegmentPage contains a keyset page of shown messages for a segment in display order. Full indicates whether all requested slots were
// read, Edge is the last read key (nil if empty), and Start is the lowest read slot (0 if empty).
type SegmentPage struct {
	Messages []Paged
	Full     bool
	Edge     *PageKey
	Start    int64
}

// Handoff identifies a client-stored compaction handoff by message UID, or by text when UID is absent.
type Handoff struct {
	UID, Text string
}

// CursorState tracks live, inactive, and revision counts across a lineage for validating stored-read cursors.
type CursorState struct {
	Live, Inactive, Revision int64
}

// Timeline contains a chronological page of conversation prompts.
type Timeline struct {
	Entries  []TimelineEntry
	Limit    int
	After    int64
	Returned int
	Total    int
	More     bool
	Next     int64
}

// TimelineEntry represents a single human prompt in a timeline.
type TimelineEntry struct {
	Message int64
	Session string
	Role    sessionsv1.Role
	Preview string
	Time    time.Time
	Display string
	Summary bool
	Slot    int64
}

// PromptPage contains a chronological page of shown messages starting at a specific human prompt.
type PromptPage struct {
	Messages []*sessionsv1.Message
	Message  int64
	Limit    int
	Returned int
	Offset   int
	Total    int
	Older    bool
	Newer    bool
	Next     *Cursor
}
