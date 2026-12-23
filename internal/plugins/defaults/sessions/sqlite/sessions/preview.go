package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Tool result previews truncate oversized tool results inside SQLite so transcript page loads skip megabytes of output.
// A tool result is truncated when its text exceeds the preview length unless excluded by Whole, MEDIA: references, attached media,
// agent-delivery Commands, or non-Long tools in turns with assistant MEDIA: replies.
// Envelope tools keep top-level JSON structure with bounded fields; other results keep a prefix and record original byte/char counts.

// scalarChars caps the character length of scalar string fields in preview envelopes.
const scalarChars = 256

// deliveryCommand matches CLI commands that deliver a message to another agent chat.
const deliveryCommand = `'%-p %chat%-q%Message from%'`

// fragment pairs a SQL snippet with its positional ? arguments.
type fragment struct {
	text string
	args []any
}

// add appends SQL text and its positional arguments.
func (f *fragment) add(text string, args ...any) *fragment {
	f.text += text
	f.args = append(f.args, args...)
	return f
}

// join appends another SQL fragment and its arguments.
func (f *fragment) join(other fragment) *fragment {
	return f.add(other.text, other.args...)
}

// previewByIDs loads messages matching ids in order, optionally truncating tool results in SQL according to previews.
// Truncated messages with separate media attachments are re-read in full.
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

// readCut executes a query selecting messageColumns plus preview metadata columns, marking truncated messages and clearing their versions.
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

// cutColumns scans the trailing preview metadata columns (preview_cut, preview_bytes, preview_chars) after messageColumns.
type cutColumns struct {
	row          scanner
	cut          *int64
	bytes, chars *sql.NullInt64
}

func (c cutColumns) Scan(dest ...any) error {
	return c.row.Scan(append(dest, c.cut, c.bytes, c.chars)...)
}

// messageTableColumns returns the column names of the messages table in schema order.
func messageTableColumns(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// previewColumns builds the SELECT projection and bound arguments for reading messages with truncated previews.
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

// previewCut builds the SQL predicate identifying tool result rows eligible for truncation.
func previewCut(alias string, p sessions.Previews) fragment {
	content, tool := alias+".content", `COALESCE(`+alias+`.tool_name, '')`
	var f fragment
	f.add(`(`+alias+`.role = 'tool' AND typeof(`+content+`) = 'text' AND length(`+content+`) > ?`, p.Chars)
	f.add(` AND `+tool+` NOT IN (''`+strings.Repeat(", ?", len(p.Whole))+`)`, strings2any(p.Whole)...)
	f.add(` AND instr(` + content + `, 'MEDIA:') = 0`)
	// Only command-runner tools can issue CLI delivery commands.
	f.add(` AND NOT (`+alias+`.tool_name IN (`+marks(len(p.Commands))+`) AND `+delivered(alias)+`)`, strings2any(p.Commands)...)
	f.add(` AND NOT (`+tool+` NOT IN (`+marks(len(p.Long))+`) AND `+mediaInTurn(alias)+`))`, strings2any(p.Long)...)
	return f
}

// delivered returns a SQL predicate matching tool results paired with the preceding assistant call in the same session that ran a delivery command.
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

// spellingsSQL returns SQL expressions for matching a tool call ID in full or split around its first '|'.
func spellingsSQL(id string) []string {
	bar := `instr(` + id + `, '|')`
	return []string{
		`trim(` + id + `)`,
		`CASE WHEN ` + bar + ` > 0 THEN trim(substr(` + id + `, 1, ` + bar + ` - 1)) END`,
		`CASE WHEN ` + bar + ` > 0 THEN trim(substr(` + id + `, ` + bar + ` + 1)) END`,
	}
}

// mediaInTurn returns a SQL predicate checking whether an assistant reply in the current turn contains a MEDIA: reference.
func mediaInTurn(alias string) string {
	return `EXISTS (SELECT 1 FROM messages AS pv_reply WHERE pv_reply.session_id = ` + alias + `.session_id AND pv_reply.id > ` + alias + `.id AND
		pv_reply.id < COALESCE((SELECT pv_user.id FROM messages AS pv_user WHERE pv_user.session_id = ` + alias + `.session_id AND pv_user.id > ` +
		alias + `.id AND pv_user.role = 'user' ORDER BY pv_user.id LIMIT 1), 9223372036854775807) AND pv_reply.role = 'assistant' AND
		pv_reply.content IS NOT NULL AND instr(pv_reply.content, 'MEDIA:') > 0)`
}

// previewBody builds the SQL expression for truncating tool result text, preserving envelope JSON structure when applicable.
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

// envelopeBody builds the SQL expression truncating an envelope body field, halving the budget when both stdout and stderr are text.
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

// envelopeScalar builds the SQL expression preserving booleans and numbers while truncating scalar strings to chars.
func envelopeScalar(content, key string, chars int) fragment {
	path, _ := keyPath(key)
	var f fragment
	return *f.add(`CASE json_type(`+content+`, ?) WHEN 'true' THEN json('true') WHEN 'false' THEN json('false') WHEN 'integer' THEN json_extract(`+
		content+`, ?) WHEN 'real' THEN json_extract(`+content+`, ?) WHEN 'text' THEN substr(json_extract(`+content+`, ?), 1, ?) END`, path, path, path,
		path, chars)
}

// keyPath returns the SQLite JSON path for a top-level key, or false if the key contains a double quote.
func keyPath(key string) (string, bool) {
	if strings.Contains(key, `"`) {
		return "", false
	}
	return `$."` + key + `"`, true
}
