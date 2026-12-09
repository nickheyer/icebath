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
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The media reads and writes of the admission ledger for the media collector: the paths inputs and the transcript still hold, the media
// lists of settled inputs, and the retirement candidates of the retired_media table. The collector checks and removes the files itself,
// after these return

const (
	// ledgerHostedLine starts the line that names a document shared in a hosted room, inside the prompt of the member it was shared with
	ledgerHostedLine = "\n[Shared attachment] file: "
	// ledgerHostedRequest starts the request id of an input from a hosted room
	ledgerHostedRequest = "hosted:"
)

var (
	// ledgerHostedDocument finds each document line in a hosted prompt and takes the path it names
	ledgerHostedDocument = regexp.MustCompile(regexp.QuoteMeta(ledgerHostedLine) + `([^\n]+)\n`)
	// ledgerDigestName is the name of a folder that holds media by the SHA-256 digest of its content
	ledgerDigestName = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// ledgerAPIImage is the name of an image an API turn committed, which the API media of every row holds
	ledgerAPIImage = regexp.MustCompile(`^api_[0-9a-f]{32}\.(png|jpg|gif|webp)$`)
)

// ledgerCorrupt is the permanent store error for a stored media reference without a path or a digest
func ledgerCorrupt(what string) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: "A media reference stored with an input has no " + what + ", so the media check " +
		"stopped. The input record is damaged."}
}

// mediaRefs returns the references in a decoded media list, none for a missing list or any other value Python reads as false (an empty
// object, empty text, zero, false), and the permanent store error for any other value that is not a list and for an item that is not a
// JSON object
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

// refPath returns the path of a media reference, and the permanent store error for a reference without one
func refPath(reference *jsonx.Object) (string, error) {
	path, ok := reference.Value("path").(string)
	if !ok {
		return "", ledgerCorrupt("path")
	}
	return path, nil
}

// hostedDocuments returns the references of the documents that the prompt of a hosted input names under the media root: an absolute
// path whose folder is named by a SHA-256 digest and sits in the root, and never an API image name, which the API media of every row
// hold, so the text of a member can't take the deletion of one into its hands. A ".." in the path or in the root is a name, as pathlib
// keeps it, and never the folder it would lead to, so a path that climbs out of a folder and back into the root names no document
func hostedDocuments(request, text, root string) []*jsonx.Object {
	if !strings.HasPrefix(request, ledgerHostedRequest) || root == "" || ledgerUp(root) {
		return nil
	}
	root = filepath.Clean(root)
	var out []*jsonx.Object
	for _, match := range ledgerHostedDocument.FindAllStringSubmatch(text, -1) {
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
		if same && ledgerDigestName.MatchString(filepath.Base(folder)) && !ledgerAPIImage.MatchString(name) {
			out = append(out, jsonx.NewObject("path", value, "sha256", filepath.Base(folder)))
		}
	}
	return out
}

// ledgerUp reports whether one of the names in the path, split at each separator of the system, is ".."
func ledgerUp(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// ledgerName returns the last name of the path as pathlib reads it: the names between the separators of the system past the volume, with
// the empty ones and "." left out, and empty text for a path that has none
func ledgerName(path string) string {
	parts := strings.FieldsFunc(path[len(filepath.VolumeName(path)):], func(r rune) bool { return r == '/' || r == filepath.Separator })
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

// ledgerLossy returns the bytes as text the way Python decodes UTF-8 with errors="replace": each character that is valid UTF-8 as it
// is, and one replacement character for each longest start of a character that no valid character continues, so a run of bad bytes
// gives as many replacement characters as Python's decoder gives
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

// ledgerBadRun returns the length of the longest start of a UTF-8 character at the front of b, which is not a whole character: the
// lead byte and every byte after it that a valid character with that lead could still hold, and 1 for a byte that leads no character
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

// heldMedia returns the paths the inputs still hold: the media and the hosted documents of every input that is not terminal, and the API
// media of every input, which stay history of their conversation after the turn
func heldMedia(ctx context.Context, q querier, root string) (map[string]bool, error) {
	// The prompt is read as bytes: a stored payload keeps a lone surrogate as an escape, which reads back as bytes that are not UTF-8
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

// mentionsIn returns the paths of the references that a message above the message id after mentions, any message when after is 0, by
// the tail of the path under its digest folder with either slash, as it is or escaped as JSON text. The digests go to the store as one
// JSON list, so the statement stays the same size for any count of references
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

// UnheldMedia returns which of the references nothing holds any more, inside one write that writes nothing, so no admission commits
// while the held set is read.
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

// RecordRetiredMedia records the references as media retirement candidates keyed by the digest of their paths, in one write. The first
// record of a path wins. A value is the reference as json.dumps writes it, keys in their order and text past ASCII escaped, so a lone
// surrogate in a path is kept and a number JSON has no form for is written as Python writes it.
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

// DropRetiredCandidates deletes the retirement candidates with the keys in one write, once the collector removed their files.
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

// HistoryMentions returns, from one snapshot, the highest message id in the store and the paths of the references that a message
// mentions.
func (l ledger) HistoryMentions(ctx context.Context, refs []*jsonx.Object) (int64, map[string]bool, error) {
	var mark int64
	var mentioned map[string]bool
	err := l.s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&mark); err != nil {
			return err
		}
		var err error
		mentioned, err = mentionsIn(ctx, tx, refs, 0)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return mark, mentioned, nil
}

// SettledMedia returns the attachments_v1 and native_text_v1 media lists of every terminal admission that has one, one list per row.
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

// RetiredCandidates returns the key and the decoded value of every retirement candidate of the kind, in key order. Any kind but media
// reads the spill candidates, as upstream reads its spill prefix for every kind but media.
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
			return nil, fault.Refuse(fault.ReasonStorageUnavailable, "value_json", "a stored retirement candidate is not JSON text")
		}
		out = append(out, authority.RetiredCandidate{Key: key, Value: value})
	}
	return out, rows.Err()
}
