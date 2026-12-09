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

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Pages reads a transcript a page at a time, in the order a person reads it. A shown message is one row per message_uid: of the rows of
// a uid that are not model-only and are active or folded by compaction, the one with the greatest (active, id). Its place is its slot,
// COALESCE(display_slot, id), which no compaction, prune or continuation moves.
type Pages interface {
	// Page returns one chronological page that read selects. The display view pages shown messages, the model view the active rows and
	// the all view every row, rewound ones included. With read.Lineage the page spans the compression lineage of the session, root first,
	// and each message shows once across its segments. More tells whether rows remain past the page, and Next is the cursor for the page
	// before it, set only for a Latest read that left older rows. Previews in read cut long tool results inside the store and mark them
	// truncated. Page fails with an invalid_params refusal when read.Check fails or when read.Before belongs to another conversation, and
	// a limit of 0 returns an empty page after those checks. A session the store does not have reads an empty page.
	Page(ctx context.Context, id string, read Read) (Page, error)
	// Expand returns one shown message of the session, or of its resume lineage when lineage is true, with its whole content. It returns
	// nil when no such row exists, when the row was rewound or is model-only, or when it belongs to another conversation.
	Expand(ctx context.Context, id string, message int64, lineage bool) (*sessionsv1.Message, error)
	// Generations returns the shown messages of the lineage, root first, for the session at its tip: each message once across every
	// segment, and not at all when its newest row was removed, as a resume shows them. The rows and the removed rows' uids are read in one
	// read transaction. Each key holds the message's durable id twice: as its position and as Durable.
	Generations(ctx context.Context, id string, lineage []string) ([]Paged, error)
	// SegmentPage returns one keyset page of the shown messages of one segment, read in one read transaction. After is the key of the
	// message the cursor names. The page starts at that message's slot now: the slot of its newest shown copy, else of the live summary
	// that carries its uid, else its own slot while it is shown, else Position when it was rewound or deleted. It holds count slots past
	// that place in reading order (newest first when latest), counting the place itself when inclusive. A nil after starts at the newest
	// end when latest and at the oldest end otherwise.
	SegmentPage(ctx context.Context, id string, latest bool, after *PageKey, count int, inclusive bool) (SegmentPage, error)
	// HandoffRows returns, for each shown message among shown (rows of the lineage segments), the stored rows that can hold a compaction
	// handoff: first each summary standing alone before the message, then every earlier stored copy of its message (same message_uid)
	// that can, then the row itself when it can, each group in id order. A summary standing alone is a row only the model reads that holds
	// a handoff, whose message no person is shown and that is not the marker of a rolling summary; it stands before the first message
	// after it in its session that a person is shown. A row can hold one when it is a user or assistant row that is a summary or whose
	// text holds a compaction marker; the caller confirms each. A shown message without candidates has no entry, and a summary standing
	// alone that shown names gets the same entry, so the summaries before it in its session are found whether or not a message holds them.
	// Under the key 0 come, in id order, the summaries standing alone in each of segments above every row of that segment whose message a
	// person is shown: no message of their session holds them, and the caller shows each before the first message of its read whose
	// place is above the summary's id, or at the newest end while there is none. Those are read even when shown is empty.
	HandoffRows(ctx context.Context, shown []int64, segments []string) (map[int64][]*sessionsv1.Message, error)
	// HandoffsBefore returns the stored copies of handoffs that a shown message of the segment at a slot below before holds, found the
	// way HandoffRows finds them, a summary standing alone held by the message it stands before, in id order. A handoff with a uid
	// matches the copies with that uid; one without matches only the copies stored without a uid, by their stored text.
	HandoffsBefore(ctx context.Context, id string, before int64, handoffs []Handoff) ([]*sessionsv1.Message, error)
	// CallsBefore returns the tool calls, with their uids, of the limit newest assistant rows that call tools among the segments with an
	// id below before, rows of every visibility, nearest first.
	CallsBefore(ctx context.Context, segments []string, before int64, limit int) ([][]*sessionsv1.ToolCall, error)
	// CursorState returns the counts a stored-read cursor checks over the lineage. An empty lineage counts the session alone, and a
	// session the store does not have counts zero.
	CursorState(ctx context.Context, id string, through int64, lineage []string) (CursorState, error)
}

// Timelines reads the prompts a person sent in a conversation and the page of shown messages that starts at one of them.
type Timelines interface {
	// Timeline returns the human prompts of the session and its compression lineage in display order, at most limit after the prompt
	// whose slot is after, read from one snapshot. 0 starts at the first prompt. One session pages by slot, its display order, past the slot
	// after whether or not it still shows. Across a lineage the page starts after the prompt at that place, and over again when the lineage
	// no longer shows it. An entry is the shown user row of a slot whose preview is not empty: synthetic notices, summaries and steer rows
	// without their words are left out, and a preview keeps at most PromptPreview characters. A limit outside 1 to TimelineLimit and an
	// after below 0 fail with an invalid_params refusal, and a session the store does not have reads an empty timeline.
	Timeline(ctx context.Context, id string, limit int, after int64) (Timeline, error)
	// Jump returns at most limit shown messages that start at the human prompt message, with the place of that prompt among the shown
	// messages of the lineage. Previews cut long tool results the way Page cuts them. Jump returns nil when message is not a shown prompt
	// of the session or its lineage, and never a page with a hole: a row that vanishes between reads ends the page before it.
	// Previews that fail Check and a limit outside 1 to JumpLimit fail with an invalid_params refusal.
	Jump(ctx context.Context, id string, message int64, limit int, previews *Previews) (*PromptPage, error)
}

const (
	// TimelineLimit is the most prompts a timeline page holds, and the number it holds when the caller names no limit
	TimelineLimit = 500
	// JumpLimit is the most shown messages a jump page holds, and the number it holds when the caller names no limit
	JumpLimit = 120
	// PromptPreview is the most characters a timeline preview keeps, the last of them an ellipsis when the prompt was cut
	PromptPreview = 120
	// CallsLimit is the number of assistant rows CallsBefore returns when the caller names no limit
	CallsLimit = 16
)

// Word returns the wire name of the view: active, display or all. It returns an empty string for a value that is not a view.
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

// ViewOf returns the view with the wire name word, and false when no view has that name.
func ViewOf(word string) (View, bool) {
	for _, v := range []View{Model, Display, All} {
		if v.Word() == word {
			return v, true
		}
	}
	return Model, false
}

// Previews asks a read to cut long tool results inside the store. Chars is the most characters a cut result keeps. A result of a tool in
// Whole stays whole, and so does a result without a tool name, one holding a media reference, one stored as structured content, and
// the result of a call of a tool in Commands that delivered a message to another agent on the command line. A result of a tool that is
// in neither Whole nor Long also stays whole when an assistant row with a media reference follows it in its turn. A result of a tool in
// an envelope whose text is a JSON object keeps the envelope: each body key cut to Chars (stdout and stderr to half of it when both are
// text), the error key, and the scalar keys cut to 256 characters.
type Previews struct {
	Chars int
	// Tools whose results draw a card and are never cut, and tools whose long text results are cut even when media follows them
	Whole, Long []string
	// Tools that run the commands the model writes, as the terminal does: the result of a call of one of them that sent a message to
	// another agent's chat on the command line stays whole
	Commands  []string
	Envelopes []Envelope
}

// Envelope names the JSON keys of the results of some tools: the long text bodies a preview cuts and the short scalars it keeps.
type Envelope struct {
	Tools, Bodies, Scalars []string
}

// Check refuses a preview length that is not a positive number.
func (p *Previews) Check() error {
	if p.Chars <= 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "tool_preview_chars", "The tool preview length must be a positive number.")
	}
	return nil
}

// cursorVersion, cursorChars and cursorTag are the version word of a cursor, the longest cursor token a read accepts and the length of
// the lineage tag
const (
	cursorVersion = "m1"
	cursorChars   = 512
	cursorTag     = 32
)

// Cursor names the oldest message of a page that a Latest read returned, so the next read returns the page before it. Position is the
// place the page was ordered by: the slot for a display read of one segment, the durable id for a lineage read and the row id for other
// reads. Durable is the id of the first stored row of the message, a removed original included, which no compaction or rotation
// moves. Tag is LineageTag of the lineage root, so a cursor of another conversation is refused and a long session id keeps the token
// short.
type Cursor struct {
	Position, Durable int64
	View              View
	Tag               string
}

// LineageTag returns the first 32 lowercase hex characters of the SHA-256 hash of the session id.
func LineageTag(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:cursorTag]
}

// CursorFor returns the cursor for a message of the lineage whose root is root.
func CursorFor(position, durable int64, view View, root string) Cursor {
	return Cursor{Position: position, Durable: durable, View: view, Tag: LineageTag(root)}
}

// Of reports whether the cursor belongs to a lineage with one of the session ids.
func (c Cursor) Of(ids []string) bool {
	for _, id := range ids {
		if LineageTag(id) == c.Tag {
			return true
		}
	}
	return false
}

// Encode returns the cursor token: the base64url text without padding of the compact JSON array
// ["m1", position, durable, view word, tag].
func (c Cursor) Encode() string {
	// Two integers and three strings always encode
	raw, _ := json.Marshal([]any{cursorVersion, c.Position, c.Durable, c.View.Word(), c.Tag})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeCursor returns the cursor of a token that Encode made. Every token it can't read fails with the same invalid_params refusal: an
// empty token or one longer than 512 characters, text that is not base64url or not a JSON array of five values, another version word, a
// position or durable id that is not a whole number from 1 to the largest int64, an unknown view, and a tag that is not 32 lowercase hex
// characters.
func DecodeCursor(token string) (Cursor, error) {
	invalid := fault.Refuse(fault.ReasonInvalidParams, "cursor", "The page cursor is not one this store gave out.")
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

// valid reports whether the position and durable id are positive, the view is known and the tag is 32 lowercase hex characters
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

// Read selects what Page reads. View picks the rows. Limit nil reads to the end, Offset skips messages, and Latest pages back from the
// newest end while the page stays in chronological order. After pages forward past a row id (0 for none), Before pages back from a
// cursor, and Lineage reads the compression lineage root to tip. Previews, when set, cut long tool results.
type Read struct {
	View    View
	Limit   *int
	Offset  int
	Latest  bool
	After   int64
	Before  *Cursor
	Lineage bool
	// Previews nil reads every result whole
	Previews *Previews
}

// Check refuses a read whose parts do not go together, with an invalid_params refusal naming the part.
func (r Read) Check() error {
	if r.After != 0 {
		switch {
		case r.Latest || r.Offset != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "A page after a message can't also start from the newest end or skip messages.")
		case r.View == Display:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "A page of shown messages pages by offset, not after a message.")
		case r.Lineage:
			return fault.Refuse(fault.ReasonInvalidParams, "after", "A page across the lineage pages by offset, not after a message.")
		}
	}
	if r.Before != nil {
		switch {
		case !r.Before.valid():
			return fault.Refuse(fault.ReasonInvalidParams, "before", "The page cursor is not one this store gave out.")
		case r.Offset != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "A page before a cursor can't also skip messages.")
		case r.After != 0:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "A page before a cursor can't also start after a message.")
		case !r.Latest:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "A page before a cursor has to start from the newest end.")
		case r.Before.View != r.View:
			return fault.Refuse(fault.ReasonInvalidParams, "before", "The page cursor was made for another view of the messages.")
		}
	}
	if r.Previews != nil {
		return r.Previews.Check()
	}
	return nil
}

// Page is one chronological page of a transcript. More tells whether rows remain past it, and Next, when set, is the cursor for the page
// before it.
type Page struct {
	Messages []*sessionsv1.Message
	More     bool
	Next     *Cursor
}

// PageKey places a shown message: Position is its slot on a segment page and its durable id on a lineage read, and Durable is the id of
// the first stored row of its message.
type PageKey struct {
	Position, Durable int64
}

// Paged is one shown message of a page with its key.
type Paged struct {
	Message *sessionsv1.Message
	Key     PageKey
}

// SegmentPage is one keyset page of the shown messages of a segment, in display order. Each row carries in its own columns what pairs
// it with the rows before the page, a tool result the uid of its call, so the page reads no row outside it. Full tells whether the
// page read every slot it asked for, so more may follow. Edge is the key of the last slot read in reading order, nil on an empty page, and Start is the lowest slot read, 0 on an
// empty page.
type SegmentPage struct {
	Messages []Paged
	Full     bool
	Edge     *PageKey
	Start    int64
}

// Handoff is a compaction handoff a client already holds: its message uid, or for a message without one, its text.
type Handoff struct {
	UID, Text string
}

// CursorState is what a stored-read cursor checks over a lineage. Live counts the active rows of the session with an id at most the
// cursor's and every active row of the other segments, Inactive counts every row that is not active, and Revision sums the transcript
// revisions of the segments and the tally of their reactions. An append to the session moves none of them, a compaction or rewind moves
// Inactive, a deleted row Live, and an edit in place or a reaction written or taken back Revision.
type CursorState struct {
	Live, Inactive, Revision int64
}

// Timeline is one page of the prompts of a conversation, oldest first. Limit and After echo the read. Returned counts the entries, Total
// counts every prompt of the conversation, More tells whether prompts follow, and Next is the slot to read after, 0 when none follow.
type Timeline struct {
	Entries  []TimelineEntry
	Limit    int
	After    int64
	Returned int
	Total    int
	More     bool
	Next     int64
}

// TimelineEntry is one human prompt of a timeline: the id of its shown row, the session that stores the row, its role, the preview, the
// time it was said, its display kind, whether the row is a summary, and its slot.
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

// PromptPage is a page of shown messages that starts at one human prompt, oldest first. Message is the prompt's row id and Limit echoes
// the read. Returned counts the messages of the page, Offset counts the shown messages before the prompt and Total every shown message.
// Older and Newer tell whether shown messages lie before and after the page. Next, set when Older is, is the cursor of the display page
// before it: a Page read of the display view with Latest, Before set to it and Lineage set when the session has a compression lineage.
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
