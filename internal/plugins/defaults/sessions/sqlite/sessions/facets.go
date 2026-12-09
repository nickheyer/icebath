package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The reads of Listing beside the session lists: the walks below a session, what a delete would take, the recency of one session, the
// bounded browse of recent conversations, the chats of the routing keys, the bots roster, the live listing and the extremes of a profile

// continuationEdge is the SQL condition that the session row under the alias c continues the one under the alias p: a summary ended p and
// c is its continuation. A branch, a subagent, a fork and a spawned session are conversations of their own and never continue one
const continuationEdge = `p.end_reason = '` + sessions.EndCompression + `' AND c.parent_session_id = p.id AND c.relation = '` +
	sessions.RelationContinuation + `'`

func (s *store) Descendants(ctx context.Context, id string) ([]sessions.Edge, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// The union never visits a session twice, so a loop of parents ends, and the walk stops at sessions.ChainLimit steps
	rows, err := db.QueryContext(ctx, `WITH RECURSIVE below(id) AS (SELECT id FROM sessions WHERE id = ?1
		UNION SELECT c.id FROM sessions c JOIN below b ON c.parent_session_id = b.id WHERE c.relation = ?2 LIMIT ?3)
		SELECT s.id, COALESCE(s.parent_session_id, ''), s.started_at FROM below JOIN sessions s ON s.id = below.id
		ORDER BY s.id <> ?1, s.started_at, s.id`, id, sessions.RelationContinuation, sessions.ChainLimit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.Edge
	for rows.Next() {
		var edge sessions.Edge
		var started float64
		if err := rows.Scan(&edge.Session, &edge.Parent, &started); err != nil {
			return nil, err
		}
		if sessions.Trusted(started) {
			edge.Started = fromSeconds(started)
		}
		out = append(out, edge)
	}
	return out, rows.Err()
}

func (s *store) Targets(ctx context.Context, id string) ([]string, error) {
	var out []string
	err := s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		out = nil
		if stored, err := sessionStored(ctx, tx, id); err != nil || !stored {
			return err
		}
		// The walk is the one a delete takes, so the list names exactly what the delete removes
		targets, err := deleteTargets(ctx, tx, id, nil)
		if err != nil {
			return err
		}
		own, err := ownConversation(ctx, tx, id, targets)
		if err != nil {
			return err
		}
		out = []string{id}
		var delegated []string
		for _, target := range targets[1:] {
			if own[target] {
				out = append(out, target)
			} else {
				delegated = append(delegated, target)
			}
		}
		out = append(out, delegated...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ownConversation returns, among the targets of a delete of the session, those of the session's own conversation: the session, the local
// conversation it belongs to with every segment its receipt lists, and every compression step from them both ways that the targets hold.
// The other targets are the sessions of its subagent conversations, because a compression step never leads to a subagent
func ownConversation(ctx context.Context, q querier, id string, targets []string) (map[string]bool, error) {
	held := map[string]bool{}
	for _, target := range targets {
		held[target] = true
	}
	owner, segments, err := localLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	own := map[string]bool{}
	var frontier []string
	for _, seed := range append([]string{id, owner}, segments...) {
		if held[seed] && !own[seed] {
			own[seed] = true
			frontier = append(frontier, seed)
		}
	}
	for len(frontier) > 0 {
		var next []string
		for _, at := range frontier {
			edges, err := continuationEdges(ctx, q, at)
			if err != nil {
				return nil, err
			}
			for _, step := range edges {
				if held[step] && !own[step] {
					own[step] = true
					next = append(next, step)
				}
			}
		}
		frontier = next
	}
	return own, nil
}

func (s *store) EmptyCandidate(ctx context.Context, id string) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sessions s WHERE s.id = ? AND COALESCE(s.title, '') = ''
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND NOT EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = s.id)`,
		id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *store) LastActive(ctx context.Context, id string) (time.Time, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer done()
	var at sql.NullFloat64
	err = db.QueryRowContext(ctx, `SELECT `+pickerActive("s")+` FROM sessions s WHERE s.id = ?`, id).Scan(&at)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, err
	case !at.Valid:
		return time.Time{}, nil
	}
	return fromSeconds(at.Float64), nil
}

func (s *store) FirstStarted(ctx context.Context, profile string) (time.Time, error) {
	scope, args := "", []any{}
	if profile != "" {
		scope, args = " AND profile = ?", append(args, profile)
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer done()
	// A start outside the trust window is no date, so a damaged row never reads as the first session
	var first sql.NullFloat64
	if err := db.QueryRowContext(ctx, `SELECT MIN(started_at) FROM sessions WHERE `+trusted("started_at")+scope, args...).Scan(&first); err != nil {
		return time.Time{}, err
	}
	if !first.Valid {
		return time.Time{}, nil
	}
	return fromSeconds(first.Float64), nil
}

func (s *store) Longest(ctx context.Context, profile string) (string, error) {
	scope, args := "", []any{}
	if profile != "" {
		scope, args = " WHERE s.profile = ?", append(args, profile)
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	var id string
	err = db.QueryRowContext(ctx, `SELECT s.id FROM sessions s`+scope+` ORDER BY (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id) DESC, s.id
		LIMIT 1`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *store) Routed(ctx context.Context, profile, platform string, active bool) ([]*sessionsv1.Session, error) {
	// The records carry the usage totals, so the deltas queued before the read are written first
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	// A chat key holds the sessions of the profile that started last on it, every one of them when two started at once
	where := []string{`COALESCE(s.session_key, '') <> ''`, `NOT EXISTS (SELECT 1 FROM sessions k WHERE k.session_key = s.session_key
		AND k.profile = s.profile AND k.started_at > s.started_at)`}
	var args []any
	if profile != "" {
		where, args = append(where, "s.profile = ?"), append(args, profile)
	}
	// SQLite's LOWER folds ASCII letters only, so the platform compares in ASCII without case
	if platform != "" {
		where, args = append(where, `LOWER(COALESCE(NULLIF(s.surface, ''), s.source)) = LOWER(?)`), append(args, platform)
	}
	if active {
		where = append(where, "s.ended_at IS NULL")
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// Each record shows as Updated the recency the list is in order of, by the rule of LastActive
	rows, err := db.QueryContext(ctx, `SELECT `+columns+`, `+pickerActive("s")+` AS recency FROM sessions s`+whereSQL(where)+`
		ORDER BY recency DESC, s.started_at DESC, s.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*sessionsv1.Session
	for rows.Next() {
		var recency sql.NullFloat64
		session, err := scan(rows, &recency)
		if err != nil {
			return nil, err
		}
		if recency.Valid {
			session.Updated = trustedStamp(recency.Float64)
		}
		list = append(list, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(list...)
	return list, nil
}

func (s *store) Recent(ctx context.Context, ask sessions.RecentAsk) ([]*sessionsv1.Session, error) {
	ask = ask.Bounded()
	if ask.Timeout <= 0 {
		return nil, &sessions.RecentTimeout{Timeout: ask.Timeout}
	}
	// The candidates are the sessions active last, before any walk, so the read stays inside its bounds however large the store is
	candidates := []string{"s.archived = 0", "s.hidden = 0", "s.relation <> '" + sessions.RelationSubagent + "'",
		"s.source <> '" + sessions.SourceSubagent + "'"}
	var args []any
	if ask.Profile != "" {
		candidates, args = append(candidates, "s.profile = ?"), append(args, ask.Profile)
	}
	if len(ask.Exclude) > 0 {
		candidates, args = append(candidates, "s.source NOT IN ("+marks(len(ask.Exclude))+")"), append(args, strings2any(ask.Exclude)...)
	}
	args = append(args, ask.Candidates, ask.Lineage, ask.Lineage, ask.Limit)
	// Each candidate climbs its compression chain to the first session, and each first session walks down to every tip of its chain. The
	// tip that did not end comes first, then the freshest, and the conversation lists that tip when its first session is listed: not
	// archived, not hidden, and a conversation of its own rather than a subagent's, a fork's or a spawned one's. Each walk unions what it
	// reached, so a loop of parents ends, and stops at the lineage bound, so a chain past the bound is left out rather than walked
	query := `WITH RECURSIVE
		candidates(id) AS (SELECT s.id FROM sessions s` + whereSQL(candidates) + `
			ORDER BY COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC LIMIT ?),
		ancestors(cur) AS (SELECT id FROM candidates
			UNION SELECT p.id FROM ancestors a JOIN sessions c ON c.id = a.cur JOIN sessions p ON ` + continuationEdge + ` LIMIT ?),
		roots(root) AS (SELECT a.cur FROM ancestors a JOIN sessions c ON c.id = a.cur
			WHERE NOT EXISTS (SELECT 1 FROM sessions p WHERE ` + continuationEdge + `)),
		chain(root, cur) AS (SELECT root, root FROM roots
			UNION SELECT h.root, c.id FROM chain h JOIN sessions p ON p.id = h.cur JOIN sessions c ON ` + continuationEdge + ` LIMIT ?),
		tips AS (SELECT h.root, h.cur, ` + pickerActive("x") + ` AS active, ROW_NUMBER() OVER (PARTITION BY h.root
			ORDER BY x.ended_at IS NULL DESC, ` + pickerActive("x") + ` DESC, h.cur DESC) AS place
			FROM chain h JOIN sessions x ON x.id = h.cur WHERE NOT EXISTS (SELECT 1 FROM sessions p JOIN sessions c ON ` + continuationEdge + `
			WHERE p.id = h.cur))
		SELECT ` + columns + `, ` + previewSQL("s") + `, r.id, COALESCE(r.title, ''), r.started_at, t.active
		FROM tips t JOIN sessions r ON r.id = t.root JOIN sessions s ON s.id = t.cur
		WHERE t.place = 1 AND r.archived = 0 AND r.hidden = 0 AND r.source <> '` + sessions.SourceSubagent + `'
			AND (r.parent_session_id IS NULL OR r.relation NOT IN ('` + sessions.RelationSubagent + `', '` + sessions.RelationFork + `', '` +
		sessions.RelationSpawned + `', '` + sessions.RelationContinuation + `'))
		ORDER BY t.active DESC, r.started_at DESC, s.id DESC LIMIT ?`
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// The driver interrupts the statement once the bounded context ends, which stops a read past its time wherever it is
	bounded, cancel := context.WithTimeout(ctx, ask.Timeout)
	defer cancel()
	list, err := recentRows(bounded, db, query, args...)
	if err != nil {
		if bounded.Err() != nil && ctx.Err() == nil {
			return nil, &sessions.RecentTimeout{Timeout: ask.Timeout}
		}
		return nil, err
	}
	s.owners(list...)
	return list, nil
}

// recentRows reads the rows of the Recent query: each tip's record with its preview, the title of its conversation's first session when
// the tip has none, the start of the first session as its start, the first session as its conversation, and its recency
func recentRows(ctx context.Context, q querier, query string, args ...any) ([]*sessionsv1.Session, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*sessionsv1.Session
	for rows.Next() {
		var raw, root, rootTitle string
		var rootStarted float64
		var active sql.NullFloat64
		session, err := scan(rows, &raw, &root, &rootTitle, &rootStarted, &active)
		if err != nil {
			return nil, err
		}
		session.Preview, session.ConversationId, session.Created = preview(raw), root, trustedStamp(rootStarted)
		if session.GetTitle() == "" {
			session.Title = rootTitle
		}
		if active.Valid {
			session.Updated = trustedStamp(active.Float64)
		}
		list = append(list, session)
	}
	return list, rows.Err()
}

// rosterPreviewLimit is how many characters of a conversation's latest line the bots roster shows before it marks the cut
const rosterPreviewLimit = 80

func (s *store) Roster(ctx context.Context, ask sessions.RosterAsk) (sessions.Roster, error) {
	var out sessions.Roster
	err := s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		out = sessions.Roster{}
		// The operator sees the sessions of every owner. Anyone else sees the sessions whose stored owner the rule gives them, which an
		// empty stamp never is
		operator := ask.User == ""
		belongs := func(user string) bool {
			return operator || authority.SameOwner(user, ask.User, ask.Rule)
		}
		scope, scoped := "", []any{}
		if ask.Profile != "" {
			scope, scoped = " AND s.profile = ?", []any{ask.Profile}
		}
		workers := make([]any, len(ask.Workers))
		for i, source := range ask.Workers {
			workers[i] = strings.ToLower(strings.TrimSpace(source))
		}
		recency := ` ORDER BY COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC`
		bot, err := rosterPick(ctx, tx, `SELECT s.id, COALESCE(s.user_id, '') FROM sessions s WHERE s.title = ? AND s.archived = 0`+scope+recency,
			append([]any{sessions.BotChat}, scoped...), belongs)
		if err != nil {
			return err
		}
		if bot != "" {
			if out.Bot, err = rosterSession(ctx, tx, bot); err != nil {
				return err
			}
		}
		// A session at this computer is one of a local conversation, by its receipt or by an adoption, or one a local surface runs. A
		// hidden session, the Bot Session among them, never wins, and a worker session is left out
		local := `(substr(COALESCE(s.chat_id, ''), 1, ` + strconv.Itoa(len(localPrefix)) + `) = '` + localPrefix + `'
			OR EXISTS (SELECT 1 FROM state_meta WHERE key = ? || s.chat_id) OR s.source IN (` + marks(len(authority.LocalSources())) + `))`
		where := `s.archived = 0 AND s.hidden = 0 AND ` + local + scope
		args := append(append([]any{adoptedPrefix}, strings2any(authority.LocalSources())...), scoped...)
		if !operator {
			where += ` AND COALESCE(s.user_id, '') <> ''`
		}
		if len(workers) > 0 {
			where += ` AND LOWER(s.source) NOT IN (` + marks(len(workers)) + `)`
			args = append(args, workers...)
		}
		last, err := rosterPick(ctx, tx, `SELECT s.id, COALESCE(s.user_id, '') FROM sessions s WHERE `+where+recency, args, belongs)
		if err != nil {
			return err
		}
		switch {
		case last != "" && out.Bot != nil && last == out.Bot.Session.GetId():
			same := *out.Bot
			out.Last = &same
		case last != "":
			if out.Last, err = rosterSession(ctx, tx, last); err != nil {
				return err
			}
		}
		if len(workers) == 0 {
			return nil
		}
		found, err := listRows(ctx, tx, false, `SELECT `+columns+` FROM sessions s WHERE LOWER(s.source) IN (`+marks(len(workers))+`)
			AND s.archived = 0 AND s.hidden = 0`+scope+recency+` LIMIT 1`, append(workers, scoped...)...)
		if err != nil {
			return err
		}
		if len(found) > 0 {
			out.Worker = found[0]
		}
		return nil
	})
	if err != nil {
		return sessions.Roster{}, err
	}
	for _, shown := range []*sessions.RosterSession{out.Bot, out.Last} {
		if shown != nil {
			s.owners(shown.Session, shown.Tip)
		}
	}
	if out.Worker != nil {
		s.owners(out.Worker)
	}
	return out, nil
}

// rosterPick runs a query of session ids and their stored owners in order and returns the first id whose owner belongs, or an empty
// string when none does. It reads the ids whole before it returns, so the transaction is free for the next statement
func rosterPick(ctx context.Context, tx *sql.Tx, query string, args []any, belongs func(user string) bool) (string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, user string
		if err := rows.Scan(&id, &user); err != nil {
			return "", err
		}
		if belongs(user) {
			return id, nil
		}
	}
	return "", rows.Err()
}

// rosterSession reads what the bots roster shows of the conversation of the session: the session, its compression tip, the title of the
// conversation's first session and the latest line of the tip's dialogue a person is shown, on one line and cut after rosterPreviewLimit
// characters
func rosterSession(ctx context.Context, q querier, id string) (*sessions.RosterSession, error) {
	session, err := get(ctx, q, id)
	if err != nil {
		return nil, err
	}
	shown := &sessions.RosterSession{Session: session, Tip: session, RootTitle: session.GetTitle()}
	tip, err := tipOn(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if tip != id {
		switch found, err := get(ctx, q, tip); {
		case err == nil:
			shown.Tip = found
		case !errors.Is(err, sessions.ErrNotFound):
			return nil, err
		}
	}
	if root := session.GetConversationId(); root != "" && root != id {
		var title string
		switch err := q.QueryRowContext(ctx, `SELECT COALESCE(title, '') FROM sessions WHERE id = ?`, root).Scan(&title); {
		case err == nil:
			shown.RootTitle = title
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	var line string
	err = q.QueryRowContext(ctx, `SELECT m.content FROM messages m WHERE m.session_id = ? AND `+displayable("m")+` AND m.role IN ('user', 'assistant')
		AND m.summary = 0 AND COALESCE(m.display_kind, '') <> 'hidden' AND TRIM(COALESCE(m.content, '')) <> '' ORDER BY m.id DESC LIMIT 1`,
		shown.Tip.GetId()).Scan(&line)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		shown.Preview = strs.Clip(strs.Line(line), rosterPreviewLimit)
	}
	return shown, nil
}

func (s *store) LiveFacts(ctx context.Context, ids []string) (sessions.LiveFacts, error) {
	facts := sessions.LiveFacts{Rows: map[string]*sessionsv1.Session{}, Ended: map[string]time.Time{},
		Pending: map[string][]*sessionsv1.Admission{}}
	if len(ids) == 0 {
		return facts, nil
	}
	asked, err := storedIDs(ids)
	if err != nil {
		return sessions.LiveFacts{}, err
	}
	err = s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		found, err := listRows(ctx, tx, false, `SELECT `+columns+` FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?))`, asked)
		if err != nil {
			return err
		}
		for _, session := range found {
			facts.Rows[session.GetId()] = session
		}
		if err := liveEnded(ctx, tx, asked, facts.Ended); err != nil {
			return err
		}
		return livePending(ctx, tx, asked, facts.Pending)
	})
	if err != nil {
		return sessions.LiveFacts{}, err
	}
	for _, session := range facts.Rows {
		s.owners(session)
	}
	return facts, nil
}

// liveEnded reads into the map, by session id, when the session that the local receipt of each asked session names ended, for each such
// session that ended. An end time outside the trust window reads as the zero time, so the session still reads as ended
func liveEnded(ctx context.Context, q querier, asked string, into map[string]time.Time) error {
	rows, err := q.QueryContext(ctx, `SELECT r.session_id, t.ended_at FROM session_receipts r JOIN sessions t ON t.id = r.target_id
		WHERE r.session_id IN (SELECT value FROM json_each(?)) AND t.ended_at IS NOT NULL`, asked)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var ended float64
		if err := rows.Scan(&id, &ended); err != nil {
			return err
		}
		into[id] = time.Time{}
		if sessions.Trusted(ended) {
			into[id] = fromSeconds(ended)
		}
	}
	return rows.Err()
}

// livePending reads into the map, by session id, the queued, started and unknown inputs of each asked session on the admission ledger, in
// the order they were admitted
func livePending(ctx context.Context, q querier, asked string, into map[string][]*sessionsv1.Admission) error {
	rows, err := q.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id IN (SELECT value FROM json_each(?))
		AND status IN ('queued', 'started', 'unknown') ORDER BY seq`, asked)
	if err != nil {
		return err
	}
	found, err := scanLedgers(rows)
	if err != nil {
		return err
	}
	for _, row := range found {
		into[row.Session] = append(into[row.Session], admissionRecord(row))
	}
	return nil
}

// admissionRecord returns the input on the ledger as the wire record: its stored fields, its payload as the stored JSON, and the text the
// payload holds under text, empty when it holds none
func admissionRecord(r ledgerRow) *sessionsv1.Admission {
	a := &sessionsv1.Admission{Id: r.ID, SessionId: r.Session, Status: r.Status, Created: trustedStamp(r.Created), Attempts: int32(r.Attempts),
		PrincipalId: string(r.Principal), RequestId: r.Request, Intent: r.Intent, Outcome: r.Outcome, OwnerEpoch: r.Epoch.Int64,
		Generation: r.Generation.Int64, Payload: r.Payload}
	if r.Started.Valid {
		a.Started = trustedStamp(r.Started.Float64)
	}
	var payload map[string]any
	if json.Unmarshal([]byte(r.Payload), &payload) == nil {
		a.Text, _ = payload["text"].(string)
	}
	return a
}
