package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Listing request limits: the cursor tag, the longest cursor accepted, and the longest search text.
const (
	cursorTag    = "l1"
	cursorMost   = 1024
	searchLetter = 200
)

// Listing refusals. A cursor is opaque: a client either hands back what it was given with the filter it used, or starts over.
var (
	errCursor = errors.New("The listing cursor is not valid for this filter. Start the listing again without a cursor.")
	errSearch = errors.New("The search text is longer than 200 characters. Shorten it and search again.")
)

// paged validates the search text and replaces a cursor in filter with the offset it carries. The cursor is bound to every other filter
// field, so a cursor issued for one listing cannot page another.
func paged(filter *sessionsv1.Filter) error {
	if utf8.RuneCountInString(filter.GetSearch()) > searchLetter {
		return server.Refuse(connect.CodeInvalidArgument, errSearch)
	}
	cursor := filter.GetCursor()
	if cursor == "" {
		return nil
	}
	if len(cursor) > cursorMost {
		return server.Refuse(connect.CodeInvalidArgument, errCursor)
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return server.Refuse(connect.CodeInvalidArgument, errCursor)
	}
	var held []json.RawMessage
	if json.Unmarshal(raw, &held) != nil || len(held) != 3 {
		return server.Refuse(connect.CodeInvalidArgument, errCursor)
	}
	var tag, digest string
	var offset int64
	if json.Unmarshal(held[0], &tag) != nil || json.Unmarshal(held[1], &offset) != nil || json.Unmarshal(held[2], &digest) != nil ||
		tag != cursorTag || offset < 0 || offset > math.MaxInt32 || digest != filterDigest(filter) {
		return server.Refuse(connect.CodeInvalidArgument, errCursor)
	}
	filter.Offset, filter.Cursor = int32(offset), ""
	return nil
}

// nextCursor returns the cursor continuing filter after a page that left sessions out, or "" when the listing is exhausted or unpaged.
func nextCursor(filter *sessionsv1.Filter, more bool) string {
	if !more || filter.GetLimit() <= 0 {
		return ""
	}
	next := int64(filter.GetOffset()) + int64(filter.GetLimit())
	if next > math.MaxInt32 {
		return ""
	}
	raw, err := json.Marshal([]any{cursorTag, next, filterDigest(filter)})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// filterDigest fingerprints every filter field that selects or orders rows, at a fixed size so a cursor stays short however long the
// filter is. Paging fields and fields that only decorate rows are left out.
func filterDigest(filter *sessionsv1.Filter) string {
	bound := proto.Clone(filter).(*sessionsv1.Filter)
	bound.Limit, bound.Offset, bound.Cursor, bound.Picker, bound.Status, bound.Tree = 0, 0, "", false, false, false
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(bound)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// fillPicker sets the picker fields of listed sessions in one store read: workspace and directory from each conversation's first session,
// and the newest visible reply of each listed segment. Preview, branch, pin, and last activity already come from the listed row, which is
// the conversation's current segment. A failed read leaves the rows as listed.
func fillPicker(ctx context.Context, store sessions.Store, listed []*sessionsv1.Session) {
	if len(listed) == 0 {
		return
	}
	roots := make([]string, 0, len(listed))
	ids := make([]string, 0, len(listed))
	for _, session := range listed {
		roots = append(roots, cmp.Or(session.GetConversationId(), session.GetId()))
		ids = append(ids, session.GetId())
	}
	facts, err := store.Picker(ctx, roots, nil, ids)
	if err != nil {
		log.Debug().Err(err).Msg("Session listing left out picker fields because they could not be read")
		return
	}
	for _, session := range listed {
		if root, ok := facts.Roots[cmp.Or(session.GetConversationId(), session.GetId())]; ok {
			session.Workspace = root.Workspace()
			session.Directory = cmp.Or(root.Directory, session.GetDirectory())
		} else {
			session.Workspace = sessions.PickerRoot{Directory: session.GetDirectory(), GitRoot: session.GetGitRoot()}.Workspace()
		}
		session.LastReply = facts.Replies[session.GetId()]
	}
}
