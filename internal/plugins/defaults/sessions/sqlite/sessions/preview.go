package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Tool result previews. A read that asks for previews cuts the text of a long tool result inside SQLite, so a page of a transcript that
// holds megabytes of command output never carries that output out of the database. The tools come from the caller: the store names none.
// A tool result is cut when its text is longer than the preview length and none of these keep it whole: its tool draws a card (Whole) or
// has no name, its text holds a MEDIA: reference, the message carries media of its own beside its text, it is the result of a call of a
// tool that runs commands (Commands) that delivered a message to another agent on the command line, or its tool is not one with long text
// results (Long) and an agent reply of its turn holds a MEDIA: reference. A result of a tool with an envelope whose text is a JSON object keeps the envelope: each body key cut
// to the preview length, stdout and stderr to half of it when both are text, the error key cut to the preview length and each scalar key
// cut to scalarChars, with absent keys left out. Any other result keeps the first characters of its text. A cut message carries the size
// of its whole text in bytes and in characters and no version, since its text is not the stored text

// scalarChars is the most characters a text value of a scalar key of an envelope keeps
const scalarChars = 256

// deliveryCommand is the LIKE pattern of a command line that sends a message to another agent's chat with the sender's signature
const deliveryCommand = `'%-p %chat%-q%Message from%'`

// fragment is SQL text with the values of its ? marks, in the order the marks come in the text
type fragment struct {
	text string
	args []any
}

// add appends the text and the values of the marks it holds
func (f *fragment) add(text string, args ...any) *fragment {
	f.text += text
	f.args = append(f.args, args...)
	return f
}

// join appends another fragment with its values
func (f *fragment) join(other fragment) *fragment {
	return f.add(other.text, other.args...)
}

// previewByIDs reads the messages with the ids, in the order of the ids, and leaves out an id the store does not have. With previews it
// cuts long tool results the way the previews ask and marks each cut message, and a cut message that carries media of its own is read
// again whole. Without previews every text is read whole
func previewByIDs(ctx context.Context, q querier, ids []int64, previews *sessions.Previews) ([]*sessionsv1.Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	text, args := `SELECT `+messageColumns+`, 0, NULL, NULL FROM messages WHERE id IN (SELECT value FROM json_each(?))`, []any{string(list)}
	if previews != nil {
		columns, err := messageTableColumns(ctx, q)
		if err != nil {
			return nil, err
		}
		selected, values := previewColumns("src", *previews, columns)
		text = `SELECT ` + messageColumns + `, preview_cut, preview_bytes, preview_chars FROM (SELECT ` + selected +
			` FROM messages AS src WHERE src.id IN (SELECT value FROM json_each(?))) AS previewed`
		args = append(values, string(list))
	}
	byID, err := readCut(ctx, q, text, args...)
	if err != nil {
		return nil, err
	}
	out := make([]*sessionsv1.Message, 0, len(ids))
	for _, id := range ids {
		m, held := byID[id]
		if !held {
			continue
		}
		if m.GetTruncated() && len(m.GetMedia()) > 0 {
			if m, err = scanMessage(q.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, id)); err != nil {
				return nil, err
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// readCut runs a query that selects messageColumns and then the three preview columns, and returns the messages by id. A cut message is
// marked truncated with the size of its whole text, and its version is cleared
func readCut(ctx context.Context, q querier, text string, args ...any) (map[int64]*sessionsv1.Message, error) {
	rows, err := q.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]*sessionsv1.Message{}
	for rows.Next() {
		var cut int64
		var size, chars sql.NullInt64
		m, err := scanMessage(cutColumns{row: rows, cut: &cut, bytes: &size, chars: &chars})
		if err != nil {
			return nil, err
		}
		if m.Truncated = cut != 0; m.Truncated {
			m.ContentBytes, m.ContentChars, m.Version = size.Int64, chars.Int64, ""
		}
		byID[m.GetId()] = m
	}
	return byID, rows.Err()
}

// cutColumns reads the three preview columns that follow the message columns of a row: whether the text was cut, and the size of the whole
// text in bytes and in characters, NULL when it was not cut
type cutColumns struct {
	row          scanner
	cut          *int64
	bytes, chars *sql.NullInt64
}

func (c cutColumns) Scan(dest ...any) error {
	return c.row.Scan(append(dest, c.cut, c.bytes, c.chars)...)
}

// messageTableColumns returns the names of the columns of the messages table, in the order of the table
func messageTableColumns(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// previewColumns returns the select list of a read with previews over the messages table under the alias: every column of columns under
// its own name, the content column cut where the previews cut it, and then preview_cut (1 for a cut text, else 0), preview_bytes and
// preview_chars (the size of the whole text in bytes and in characters, NULL when the text was not cut). It returns the values of the
// list's marks in their order
func previewColumns(alias string, p sessions.Previews, columns []string) (string, []any) {
	cut, body := previewCut(alias, p), previewBody(alias, p)
	content := alias + ".content"
	var out fragment
	for i, name := range columns {
		if i > 0 {
			out.add(", ")
		}
		column := alias + "." + sqlitex.Quote(name)
		if name == "content" {
			out.add(`CASE WHEN `).join(cut).add(` THEN `).join(body).add(` ELSE ` + column + ` END`)
		} else {
			out.add(column)
		}
		out.add(` AS ` + sqlitex.Quote(name))
	}
	out.add(`, CASE WHEN `).join(cut).add(` THEN 1 ELSE 0 END AS preview_cut`)
	out.add(`, CASE WHEN `).join(cut).add(` THEN length(CAST(` + content + ` AS BLOB)) END AS preview_bytes`)
	out.add(`, CASE WHEN `).join(cut).add(` THEN length(` + content + `) END AS preview_chars`)
	return out.text, out.args
}

// previewCut returns the SQL condition under which the previews cut the text of the row under the alias: a tool result whose text is
// longer than the preview length that nothing keeps whole
func previewCut(alias string, p sessions.Previews) fragment {
	content, tool := alias+".content", `COALESCE(`+alias+`.tool_name, '')`
	var f fragment
	f.add(`(`+alias+`.role = 'tool' AND typeof(`+content+`) = 'text' AND length(`+content+`) > ?`, p.Chars)
	f.add(` AND `+tool+` NOT IN (''`+strings.Repeat(", ?", len(p.Whole))+`)`, strings2any(p.Whole)...)
	f.add(` AND instr(` + content + `, 'MEDIA:') = 0`)
	// Only a tool that runs commands delivers a message on the command line, and with no such tool no result is a delivery
	f.add(` AND NOT (`+alias+`.tool_name IN (`+marks(len(p.Commands))+`) AND `+delivered(alias)+`)`, strings2any(p.Commands)...)
	f.add(` AND NOT (`+tool+` NOT IN (`+marks(len(p.Long))+`) AND `+mediaInTurn(alias)+`))`, strings2any(p.Long)...)
	return f
}

// delivered returns the SQL condition that the row under the alias is the result of the call that sent a message to another agent's chat on
// the command line. The call is one of the tool calls of the nearest earlier assistant row of the session whose own text holds the delivery
// command, and it answers the result by the uid of the call or by a spelling of the call id, the whole id or a part around its first |.
// Row ids run over every session of the store, so the earlier row is looked for in the result's session alone
func delivered(alias string) string {
	return `(` + alias + `.tool_call_id IS NOT NULL AND EXISTS (SELECT 1 FROM messages AS pv_issuer WHERE pv_issuer.id = (SELECT pv_prior.id FROM
		messages AS pv_prior WHERE pv_prior.session_id = ` + alias + `.session_id AND pv_prior.id < ` + alias + `.id AND pv_prior.role = 'assistant'
		ORDER BY pv_prior.id DESC LIMIT 1) AND pv_issuer.tool_calls IS NOT NULL AND CASE WHEN pv_issuer.tool_calls LIKE ` + deliveryCommand + ` AND
		json_valid(pv_issuer.tool_calls) THEN EXISTS (SELECT 1 FROM json_each(pv_issuer.tool_calls) AS pv_call WHERE pv_call.value LIKE ` +
		deliveryCommand + ` AND (CASE WHEN json_valid(pv_issuer.tool_call_uids) THEN json_extract(pv_issuer.tool_call_uids, '$[' || pv_call.key ||
		']') END = ` + alias + `.tool_call_uid OR EXISTS (SELECT 1 FROM json_each(json_array(` +
		strings.Join(spellingsSQL(`json_extract(pv_issuer.tool_calls, pv_call.fullkey || '.id')`), ", ") + `)) AS pv_named JOIN json_each(json_array(` +
		strings.Join(spellingsSQL(alias+`.tool_call_id`), ", ") + `)) AS pv_asked ON pv_named.value = pv_asked.value WHERE pv_named.value <> ''))) ELSE 0
		END))`
}

// spellingsSQL returns the SQL for the spellings of a tool call id that a result and its call pair by: the whole id trimmed, and when it
// holds a |, the part before the first | and the part after it, each trimmed, NULL when it holds none
func spellingsSQL(id string) []string {
	bar := `instr(` + id + `, '|')`
	return []string{
		`trim(` + id + `)`,
		`CASE WHEN ` + bar + ` > 0 THEN trim(substr(` + id + `, 1, ` + bar + ` - 1)) END`,
		`CASE WHEN ` + bar + ` > 0 THEN trim(substr(` + id + `, ` + bar + ` + 1)) END`,
	}
}

// mediaInTurn returns the SQL condition that an agent reply of the turn of the row under the alias holds a MEDIA: reference. The turn runs
// from the row to the next user row of the session, or to the end of the session
func mediaInTurn(alias string) string {
	return `EXISTS (SELECT 1 FROM messages AS pv_reply WHERE pv_reply.session_id = ` + alias + `.session_id AND pv_reply.id > ` + alias + `.id AND
		pv_reply.id < COALESCE((SELECT pv_user.id FROM messages AS pv_user WHERE pv_user.session_id = ` + alias + `.session_id AND pv_user.id > ` +
		alias + `.id AND pv_user.role = 'user' ORDER BY pv_user.id LIMIT 1), 9223372036854775807) AND pv_reply.role = 'assistant' AND
		pv_reply.content IS NOT NULL AND instr(pv_reply.content, 'MEDIA:') > 0)`
}

// previewBody returns the SQL for the cut text of the row under the alias: the envelope of a tool whose results have one when the text is a
// JSON object with a body key that holds text, and otherwise the first characters of the text. The JSON functions run only once the text
// is valid JSON, since SQLite may evaluate every part of an AND
func previewBody(alias string, p sessions.Previews) fragment {
	content := alias + ".content"
	var f fragment
	for _, envelope := range p.Envelopes {
		var bodies, scalars []string
		var test fragment
		for _, key := range envelope.Bodies {
			if path, ok := keyPath(key); ok {
				bodies = append(bodies, key)
				if test.text != "" {
					test.add(` OR `)
				}
				test.add(`json_type(`+content+`, ?) = 'text'`, path)
			}
		}
		for _, key := range envelope.Scalars {
			if _, ok := keyPath(key); ok {
				scalars = append(scalars, key)
			}
		}
		if len(envelope.Tools) == 0 || len(bodies) == 0 {
			continue
		}
		var pairs fragment
		for _, key := range bodies {
			pairs.add(`?, `, key).join(envelopeBody(content, key, p.Chars)).add(`, `)
		}
		pairs.add(`'error', `).join(envelopeScalar(content, "error", p.Chars))
		for _, key := range scalars {
			pairs.add(`, ?, `, key).join(envelopeScalar(content, key, scalarChars))
		}
		f.add(` WHEN COALESCE(`+alias+`.tool_name, '') IN (`+marks(len(envelope.Tools))+`) AND substr(ltrim(`+content+`), 1, 1) = '{' AND json_valid(`+
			content+`) THEN CASE WHEN (`, strings2any(envelope.Tools)...).join(test).add(`) THEN json_patch('{}', json_object(`).join(pairs).
			add(`)) ELSE substr(`+content+`, 1, ?) END`, p.Chars)
	}
	if f.text == "" {
		return fragment{text: `substr(` + content + `, 1, ?)`, args: []any{p.Chars}}
	}
	var out fragment
	return *out.add(`CASE`).join(f).add(` ELSE substr(`+content+`, 1, ?) END`, p.Chars)
}

// envelopeBody returns the SQL for a body key of an envelope: its text cut to chars, NULL when the key holds no text. stdout and stderr keep
// half of chars, at least one character, when the other of the two holds text too
func envelopeBody(content, key string, chars int) fragment {
	path, _ := keyPath(key)
	var limit fragment
	limit.add(`?`, chars)
	if other := map[string]string{"stdout": "stderr", "stderr": "stdout"}[key]; other != "" {
		otherPath, _ := keyPath(other)
		limit = fragment{}
		limit.add(`CASE WHEN json_type(`+content+`, ?) = 'text' THEN MAX(? / 2, 1) ELSE ? END`, otherPath, chars, chars)
	}
	var f fragment
	return *f.add(`CASE WHEN json_type(`+content+`, ?) = 'text' THEN substr(json_extract(`+content+`, ?), 1, `, path, path).join(limit).add(`) END`)
}

// envelopeScalar returns the SQL for a scalar key of an envelope: true and false as JSON, a number as it is, text cut to chars, and NULL
// for an absent key or any other value
func envelopeScalar(content, key string, chars int) fragment {
	path, _ := keyPath(key)
	var f fragment
	return *f.add(`CASE json_type(`+content+`, ?) WHEN 'true' THEN json('true') WHEN 'false' THEN json('false') WHEN 'integer' THEN json_extract(`+
		content+`, ?) WHEN 'real' THEN json_extract(`+content+`, ?) WHEN 'text' THEN substr(json_extract(`+content+`, ?), 1, ?) END`, path, path, path,
		path, chars)
}

// keyPath returns the JSON path of a top-level key, and false for a key that holds a double quote, which no JSON path of SQLite can name
func keyPath(key string) (string, bool) {
	if strings.Contains(key, `"`) {
		return "", false
	}
	return `$."` + key + `"`, true
}
