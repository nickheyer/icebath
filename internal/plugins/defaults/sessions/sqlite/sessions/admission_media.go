package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Media queries and retirement-candidate tracking for the admission ledger media collector.

const (
	// ledgerHostedLine prefixes a shared attachment path line in a hosted room prompt.
	ledgerHostedLine = "\n[Shared attachment] file: "
	// ledgerHostedRequest prefixes request IDs from hosted rooms.
	ledgerHostedRequest = "hosted:"
)

var (
	// ledgerHostedDocument matches shared attachment lines in a hosted prompt and captures the path.
	ledgerHostedDocument = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(regexp.QuoteMeta(ledgerHostedLine) + `([^\n]+)\n`)
	})
	// ledgerDigestName matches a directory name formatted as a SHA-256 hex digest.
	ledgerDigestName = lazyRegexp(`^[0-9a-f]{64}$`)
	// ledgerAPIImage matches filenames of images committed by API turns.
	ledgerAPIImage = lazyRegexp(`^api_[0-9a-f]{32}\.(png|jpg|gif|webp)$`)
)

// ledgerCorrupt returns a permanent StoreError for a malformed stored media reference.
func ledgerCorrupt(what string) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: "Stored input media reference is missing " + what + "; media check stopped due to a damaged input record."}
}

// mediaRefs decodes a JSON value into media reference objects, returning nil for falsy values
// and a permanent store error for non-list values or non-object entries.
func mediaRefs(value any) ([]*jsonx.Object, error) {
	if !jsonx.Truthy(value) {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, ledgerCorrupt("list")
	}
	out := make([]*jsonx.Object, 0, len(items))
	for _, item := range items {
		reference, ok := item.(*jsonx.Object)
		if !ok {
			return nil, ledgerCorrupt("path")
		}
		out = append(out, reference)
	}
	return out, nil
}

// refPath extracts the path string from a media reference object, failing with a permanent store error if missing.
func refPath(reference *jsonx.Object) (string, error) {
	path, ok := reference.Value("path").(string)
	if !ok {
		return "", ledgerCorrupt("path")
	}
	return path, nil
}

// hostedDocuments extracts valid attachment references from a hosted prompt under root.
// Paths must be absolute, omit "..", reside directly in a SHA-256 subdirectory of root, and not match API image names.
func hostedDocuments(request, text, root string) []*jsonx.Object {
	if !strings.HasPrefix(request, ledgerHostedRequest) || root == "" || ledgerUp(root) {
		return nil
	}
	root = filepath.Clean(root)
	var out []*jsonx.Object
	for _, match := range ledgerHostedDocument().FindAllStringSubmatch(text, -1) {
		value := match[1]
		if !filepath.IsAbs(value) || ledgerUp(value) {
			continue
		}
		folder := filepath.Dir(filepath.Clean(value))
		within := filepath.Dir(folder)
		same := within == root
		if runtime.GOOS == "windows" {
			same = strings.EqualFold(within, root)
		}
		name := ledgerName(value)
		if same && ledgerDigestName().MatchString(filepath.Base(folder)) && !ledgerAPIImage().MatchString(name) {
			out = append(out, jsonx.NewObject("path", value, "sha256", filepath.Base(folder)))
		}
	}
	return out
}

// ledgerUp reports whether path contains any ".." segment.
func ledgerUp(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// ledgerName returns the final non-empty, non-"." path segment after the volume name, matching Python pathlib behavior.
func ledgerName(path string) string {
	parts := strings.FieldsFunc(path[len(filepath.VolumeName(path)):], func(r rune) bool { return r == '/' || r == filepath.Separator })
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

// ledgerLossy decodes b as UTF-8 with maximal-subpart error replacement matching Python's errors="replace".
func ledgerLossy(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	for len(b) > 0 {
		if r, size := utf8.DecodeRune(b); r != utf8.RuneError || size > 1 {
			out.Write(b[:size])
			b = b[size:]
			continue
		}
		out.WriteRune(utf8.RuneError)
		b = b[ledgerBadRun(b):]
	}
	return out.String()
}

// ledgerBadRun returns the byte length of the invalid UTF-8 maximal subpart at the start of b.
func ledgerBadRun(b []byte) int {
	need, lo, hi := 0, byte(0x80), byte(0xbf)
	switch c := b[0]; {
	case c >= 0xc2 && c <= 0xdf:
		need = 1
	case c == 0xe0:
		need, lo = 2, 0xa0
	case c >= 0xe1 && c <= 0xec || c == 0xee || c == 0xef:
		need = 2
	case c == 0xed:
		need, hi = 2, 0x9f
	case c == 0xf0:
		need, lo = 3, 0x90
	case c >= 0xf1 && c <= 0xf3:
		need = 3
	case c == 0xf4:
		need, hi = 3, 0x8f
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		n++
		lo, hi = 0x80, 0xbf
	}
	return n
}

// heldMedia returns all media paths referenced by non-terminal admissions (plus hosted documents)
// and by any admission's api_turn_v1.media list.
func heldMedia(ctx context.Context, q querier, root string) (map[string]bool, error) {
	// Cast text to BLOB because stored payloads may escape lone surrogates that decode as non-UTF-8 bytes.
	rows, err := q.QueryContext(ctx, `SELECT status, request_id, json_extract(payload_json, '$.attachments_v1.media', '$.native_text_v1.media',
		'$.api_turn_v1.media'), CASE WHEN status <> 'terminal' AND substr(request_id, 1, ?) = ? THEN CAST(json_extract(payload_json, '$.text') AS BLOB)
		END FROM admissions WHERE status <> 'terminal' OR json_type(payload_json, '$.api_turn_v1.media') IS NOT NULL`,
		len(ledgerHostedRequest), ledgerHostedRequest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var status, request, encoded string
		var prompt []byte
		if err := rows.Scan(&status, &request, &encoded, &prompt); err != nil {
			return nil, err
		}
		value, err := jsonx.DecodeLoose([]byte(encoded))
		lists, ok := value.([]any)
		if err != nil || !ok || len(lists) != 3 {
			return nil, ledgerCorrupt("list")
		}
		references, err := mediaRefs(lists[2])
		if err != nil {
			return nil, err
		}
		if status != string(authority.AdmissionTerminal) {
			for _, list := range lists[:2] {
				more, err := mediaRefs(list)
				if err != nil {
					return nil, err
				}
				references = append(references, more...)
			}
			references = append(references, hostedDocuments(request, string(prompt), root)...)
		}
		for _, reference := range references {
			path, err := refPath(reference)
			if err != nil {
				return nil, err
			}
			held[path] = true
		}
	}
	return held, rows.Err()
}

// mentionsIn returns paths from references mentioned in messages with id > after (or all messages if after == 0).
// Digests are bound as a single JSON array parameter so the SQL query size remains constant.
func mentionsIn(ctx context.Context, q querier, references []*jsonx.Object, after int64) (map[string]bool, error) {
	mentioned := map[string]bool{}
	needles := map[string]string{}
	var digests []string
	for _, reference := range references {
		path, err := refPath(reference)
		if err != nil {
			return nil, err
		}
		digest, ok := reference.Value("sha256").(string)
		if !ok {
			return nil, ledgerCorrupt("digest")
		}
		for _, separator := range []string{"/", `\`} {
			tail := digest + separator + ledgerName(path)
			needles[tail] = path
			if escaped, err := jsonx.Dumps(tail, jsonx.Style{}); err == nil && len(escaped) >= 2 {
				needles[string(escaped[1:len(escaped)-1])] = path
			}
		}
		if !slices.Contains(digests, digest) {
			digests = append(digests, digest)
		}
	}
	if len(digests) == 0 {
		return mentioned, nil
	}
	slices.Sort(digests)
	list, err := json.Marshal(digests)
	if err != nil {
		return nil, err
	}
	query := `WITH digests(value) AS MATERIALIZED (SELECT value FROM json_each(?)) SELECT content FROM messages
		WHERE EXISTS (SELECT 1 FROM digests WHERE instr(content, digests.value))`
	args := []any{string(list)}
	if after > 0 {
		query, args = query+` AND id > ?`, append(args, after)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var content []byte
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		text := ledgerLossy(content)
		for needle, path := range needles {
			if strings.Contains(text, needle) {
				mentioned[path] = true
			}
		}
	}
	return mentioned, rows.Err()
}

// UnheldMedia returns which media references are no longer referenced by any admission or message history.
// It runs inside a write transaction so no admission commits concurrently with the scan.
func (l ledger) UnheldMedia(ctx context.Context, refs []*jsonx.Object, after int64, retain bool, root string) (authority.Unheld, error) {
	var answer authority.Unheld
	err := l.s.write(ctx, func(tx *sql.Tx) error {
		held, err := heldMedia(ctx, tx, root)
		if err != nil {
			return err
		}
		if retain {
			mentioned, err := mentionsIn(ctx, tx, refs, after)
			if err != nil {
				return err
			}
			for path := range mentioned {
				held[path] = true
			}
		}
		answer = authority.Unheld{Held: held}
		for _, reference := range refs {
			path, err := refPath(reference)
			if err != nil {
				return err
			}
			if !held[path] {
				answer.Candidates = append(answer.Candidates, reference)
			}
		}
		return nil
	})
	if err != nil {
		return authority.Unheld{}, err
	}
	return answer, nil
}

// RecordRetiredMedia records media retirement candidates keyed by path SHA-256 digest (first write wins).
func (l ledger) RecordRetiredMedia(ctx context.Context, refs []*jsonx.Object) error {
	type record struct{ key, value string }
	records := make([]record, 0, len(refs))
	for _, reference := range refs {
		key, value, err := mediaCandidate(reference)
		if err != nil {
			return err
		}
		records = append(records, record{key, value})
	}
	return l.s.write(ctx, func(tx *sql.Tx) error {
		for _, r := range records {
			if err := insertMedia(ctx, tx, r.key, r.value); err != nil {
				return err
			}
		}
		return nil
	})
}

// DropRetiredCandidates deletes retired_media rows matching the given keys.
func (l ledger) DropRetiredCandidates(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return l.s.write(ctx, func(tx *sql.Tx) error {
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx, `DELETE FROM retired_media WHERE key = ?`, key); err != nil {
				return err
			}
		}
		return nil
	})
}

// HistoryMentions returns the highest message ID and the set of reference paths mentioned in messages under one snapshot.
func (l ledger) HistoryMentions(ctx context.Context, refs []*jsonx.Object) (int64, map[string]bool, error) {
	var mark int64
	var mentioned map[string]bool
	err := l.s.ledgerSnapshot(ctx, func(q querier) error {
		mark, mentioned = 0, nil
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&mark); err != nil {
			return err
		}
		var err error
		mentioned, err = mentionsIn(ctx, q, refs, 0)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return mark, mentioned, nil
}

// SettledMedia returns the attachments_v1 and native_text_v1 media lists for every terminal admission that has them.
func (l ledger) SettledMedia(ctx context.Context) ([][]*jsonx.Object, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT json_extract(payload_json, '$.attachments_v1.media', '$.native_text_v1.media') FROM admissions
		WHERE status = 'terminal' AND (json_type(payload_json, '$.attachments_v1.media') IS NOT NULL
		OR json_type(payload_json, '$.native_text_v1.media') IS NOT NULL) ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	encoded, err := collect(rows)
	if err != nil {
		return nil, err
	}
	out := make([][]*jsonx.Object, 0, len(encoded))
	for _, text := range encoded {
		value, err := jsonx.DecodeLoose([]byte(text))
		lists, ok := value.([]any)
		if err != nil || !ok || len(lists) != 2 {
			return nil, ledgerCorrupt("list")
		}
		var media []*jsonx.Object
		for _, list := range lists {
			references, err := mediaRefs(list)
			if err != nil {
				return nil, err
			}
			media = append(media, references...)
		}
		out = append(out, media)
	}
	return out, nil
}

// RetiredCandidates returns retired_media entries for kind (defaulting non-media kinds to spillover), ordered by key.
func (l ledger) RetiredCandidates(ctx context.Context, kind authority.CandidateKind) ([]authority.RetiredCandidate, error) {
	if kind != authority.CandidateMedia {
		kind = authority.CandidateSpillover
	}
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT key, value_json FROM retired_media WHERE kind = ? ORDER BY key`, string(kind))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []authority.RetiredCandidate
	for rows.Next() {
		var key, text string
		if err := rows.Scan(&key, &text); err != nil {
			return nil, err
		}
		value, err := jsonx.DecodeLoose([]byte(text))
		if err != nil {
			return nil, fault.Refuse(fault.ReasonStorageUnavailable, "value_json", "stored retirement candidate is not valid JSON")
		}
		out = append(out, authority.RetiredCandidate{Key: key, Value: value})
	}
	return out, rows.Err()
}
