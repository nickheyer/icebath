package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Export returns the sessions the filter matches, each whole: every message it stores with its state flags and reactions, its system
// prompt and tools, the session fields a backup keeps, and every column of its stored row (upstream _export_row). A hidden session comes only when the filter asks for hidden sessions or names
// ids. With lineage, each session brings its compression lineage, root to tip, each session once. With merged, each lineage a matching
// session is in comes once, as one transcript: the tip's session, prompt and tools with the messages of every session of the lineage, root
// to tip, and the ids of those sessions in Segments (upstream export_session_lineage). The matching sessions come in the order of their
// recency, the session that moved last first, then by start and id, newest first (upstream export_all)
func (s *store) Export(ctx context.Context, request *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	filter := request.GetFilter()
	where, args := s.where(filter, true)
	if !filter.GetIncludeHidden() && len(filter.GetIds()) == 0 {
		where = append(where, "s.hidden = 0")
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id FROM sessions s`+whereSQL(where)+
		` ORDER BY COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	ids, err := collect(rows)
	if err != nil {
		return nil, err
	}
	if !request.GetLineage() && !request.GetMerged() {
		out := make([]*sessionsv1.Transcript, 0, len(ids))
		for _, id := range ids {
			t, err := exported(ctx, db, id)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, nil
	}
	var out []*sessionsv1.Transcript
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		chain, err := compressionLineage(ctx, db, id)
		if err != nil {
			return nil, err
		}
		var segments []*sessionsv1.Transcript
		for _, member := range chain {
			if seen[member] && !request.GetMerged() {
				continue
			}
			seen[member] = true
			t, err := exported(ctx, db, member)
			if err != nil {
				return nil, err
			}
			segments = append(segments, t)
		}
		switch {
		case !request.GetMerged():
			out = append(out, segments...)
		case len(segments) > 0:
			out = append(out, lineageTranscript(segments))
		}
	}
	return out, nil
}

// lineageTranscript joins the transcripts of one compression lineage, root first, into one: the tip's session, stored row, system prompt
// and tools, every message of the lineage in order, and in Segments the id of each session it joins, root first (upstream
// lineage_session_ids)
func lineageTranscript(segments []*sessionsv1.Transcript) *sessionsv1.Transcript {
	tip := segments[len(segments)-1]
	out := &sessionsv1.Transcript{Session: tip.GetSession(), SystemPrompt: tip.GetSystemPrompt(), Tools: tip.GetTools(), Row: tip.GetRow()}
	for _, segment := range segments {
		out.Segments = append(out.Segments, segment.GetSession().GetId())
		out.Messages = append(out.Messages, segment.GetMessages()...)
	}
	return out
}

// exported reads one session whole for an export: the session with the fields a backup keeps, every message with its state flags and its
// reactions, the cleared marks left out, the system prompt with its tools, and every column of the stored row
func exported(ctx context.Context, q querier, id string) (*sessionsv1.Transcript, error) {
	session, err := get(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(billing_mode, ''), COALESCE(project_id, ''), COALESCE(transport_profile, ''),
		fork_after_row_id FROM sessions WHERE id = ?`, id).Scan(&session.BillingMode, &session.ProjectId, &session.TransportProfile,
		&session.ForkAfterRowId); err != nil {
		return nil, err
	}
	list, err := messages(ctx, q, id, sessions.All)
	if err != nil {
		return nil, err
	}
	if err := reacted(ctx, q, list); err != nil {
		return nil, err
	}
	prompt, err := systemPrompt(ctx, q, id)
	if err != nil {
		return nil, err
	}
	offered, err := offeredTools(ctx, q, id)
	if err != nil {
		return nil, err
	}
	row, err := storedRow(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return &sessionsv1.Transcript{Session: session, Messages: list, SystemPrompt: prompt, Tools: offered, Row: row}, nil
}

// storedRow returns every column of the session's stored row as one JSON object keyed by column name, the row upstream's export gives
// (_export_row): text as text, numbers as numbers, and NULL and a float that is no finite number as null
func storedRow(ctx context.Context, q querier, id string) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT * FROM sessions WHERE id = ?`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if !rows.Next() {
		return "", cmp.Or(rows.Err(), sql.ErrNoRows)
	}
	values := make([]any, len(names))
	targets := make([]any, len(names))
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		return "", err
	}
	out := jsonx.NewObject()
	for i, name := range names {
		switch v := values[i].(type) {
		case []byte:
			out.Set(name, string(v))
		case float64:
			out.Set(name, finiteOrNone(v))
		default:
			out.Set(name, v)
		}
	}
	data, err := out.MarshalJSON()
	return string(data), err
}

// importSource is the label Import gives a session whose transcript names no source. Such a row is history an import made, which the
// history control of bindings_history.go reads as owner history
const importSource = "import"

// Import stores the transcripts as sessions, each in its profile, in one write, the way upstream's import_sessions stores a payload. An
// import runs on this computer for its owner, so every session it creates is bound to the owner by a history-control binding, and only that
// owner may edit the history it brought in. A session already stored is skipped. A conversation of another agent, a transcript with no id
// whose origin names where it came from, is looked up inside the write and skipped as existing when an earlier import stored it, so two
// imports of one conversation never both store it. Every session is stored first, and then linked to the session it came from when that
// session is stored in its profile and the link closes no loop of parents; the others are counted as detached. The deletion marker of an
// id the import restores is lifted with it, so the restored session takes turns again (ruling 3.16), and a session that ended for a
// compression whose continuation never came is opened again, so the imported conversation is never stuck closed
func (s *store) Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error) {
	subject, err := authority.HostOwner()
	if err != nil {
		return nil, err
	}
	// Read before the write, so a retried write sees them as they were given: the conversations of other agents among the transcripts, and
	// the project each session stays filed under, which must name a project this computer keeps and has not archived, or empty text for a
	// session the user took out of every project
	foreign := map[*sessionsv1.Transcript]*sessions.Imported{}
	filed := map[*sessionsv1.Transcript]any{}
	for _, t := range transcripts {
		if t.GetSession() == nil {
			return nil, errors.New("No session was imported because a transcript in the import has no session.")
		}
		if t.GetSession().GetId() == "" {
			if imported, ok := sessions.ImportedOf(t); ok {
				foreign[t] = imported
			}
		}
		switch project := strings.TrimSpace(t.GetSession().GetProjectId()); {
		case project != "" && s.registry.Filed(project):
			filed[t] = project
		case project == "" && t.GetSession().GetProjectDetached():
			// An explicit detach stays one, as upstream keeps the empty project id
			filed[t] = ""
		}
	}
	out := &sessionsv1.ImportResponse{}
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		out.Ids, out.Skipped, out.Existing, out.Detached = nil, nil, nil, 0
		if err := mint(ctx, tx, transcripts, profile); err != nil {
			return err
		}
		var imported []*sessionsv1.Transcript
		for _, transcript := range sessions.ParentsFirst(transcripts) {
			session := transcript.GetSession()
			if f, ok := foreign[transcript]; ok {
				held, err := heldImport(ctx, tx, session.GetProfile(), f)
				if err != nil {
					return err
				}
				if held != "" {
					out.Existing = append(out.Existing, held)
					continue
				}
			}
			stored, err := sessionStored(ctx, tx, session.GetId())
			if err != nil {
				return err
			}
			if stored {
				out.Skipped = append(out.Skipped, session.GetId())
				continue
			}
			if err := s.importSession(ctx, tx, transcript, filed[transcript]); err != nil {
				return fmt.Errorf("The session %s could not be imported: %w", session.GetId(), err)
			}
			actor := authority.NewHistoryActor(session.GetProfile(), subject, true)
			if err := importHistoryControl(ctx, tx, actor, []string{session.GetId()}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM retired_sessions WHERE session_id = ?`, session.GetId()); err != nil {
				return err
			}
			imported = append(imported, transcript)
			out.Ids = append(out.Ids, session.GetId())
		}
		detached, err := attachParents(ctx, tx, imported)
		if err != nil {
			return err
		}
		out.Detached = int32(detached)
		// Titles land once every link is made, so a continuation takes the title its compression ancestor holds
		for _, transcript := range imported {
			if err := s.importTitle(ctx, tx, transcript); err != nil {
				return fmt.Errorf("The session %s could not be imported: %w", transcript.GetSession().GetId(), err)
			}
		}
		for _, transcript := range imported {
			if transcript.GetSession().GetEndReason() != sessions.EndCompression {
				continue
			}
			if _, err := s.reopenOrphan(ctx, tx, transcript.GetSession().GetId(), ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(out.GetIds()...)
	return out, nil
}

// mint prepares the imported sessions. A session without a profile gets the profile that the import requested. A session without an id, or
// with an id that belongs to a session in another profile, gets a new id that no stored session and no other imported session uses, so an
// import never touches sessions in another profile. A new id has ImportHex random digits because one import mints many ids within a second.
// The parent and conversation links in the other imported sessions follow a renamed session to its new id
func mint(ctx context.Context, tx *sql.Tx, transcripts []*sessionsv1.Transcript, asked string) error {
	taken := map[string]bool{}
	for _, t := range transcripts {
		taken[t.GetSession().GetId()] = true
	}
	renamed := map[string]string{}
	for _, t := range transcripts {
		session := t.GetSession()
		session.Profile = cmp.Or(session.GetProfile(), asked)
		old := session.GetId()
		if to, ok := renamed[old]; ok {
			session.Id = to
			continue
		}
		if old != "" {
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT profile FROM sessions WHERE id = ?`, old).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) || err == nil && owner == session.GetProfile() {
				continue
			}
			if err != nil {
				return err
			}
		}
		for {
			id := sessions.NewID(time.Now(), sessions.ImportHex)
			var found int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&found)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if errors.Is(err, sql.ErrNoRows) && !taken[id] {
				session.Id, taken[id] = id, true
				break
			}
		}
		if old != "" {
			renamed[old] = session.GetId()
		}
	}
	if len(renamed) == 0 {
		return nil
	}
	for _, t := range transcripts {
		session := t.GetSession()
		if parent, ok := renamed[session.GetParentId()]; ok {
			session.ParentId = parent
		}
		if conversation, ok := renamed[session.GetConversationId()]; ok {
			session.ConversationId = conversation
		}
	}
	return nil
}

// heldImport returns the session of the profile that an earlier import stored from the same conversation of another agent, and empty text
// for none: the same agent and the id of its session there when the conversation has one, otherwise the same agent and file (upstream
// _find_foreign_import_on_conn). The first such session by start wins
func heldImport(ctx context.Context, q querier, profile string, f *sessions.Imported) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, origin_json FROM sessions WHERE profile = ? AND source = ? AND origin_json IS NOT NULL
		ORDER BY started_at, id`, profile, f.Importer)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, origin string
		if err := rows.Scan(&id, &origin); err != nil {
			return "", err
		}
		held, ok := sessions.ImportedOf(&sessionsv1.Transcript{Session: &sessionsv1.Session{Peer: &sessionsv1.Peer{Origin: origin}}})
		if !ok || held.Importer != f.Importer {
			continue
		}
		if f.ID != "" && held.ID == f.ID || f.ID == "" && held.Path == f.Path {
			return id, nil
		}
	}
	return "", rows.Err()
}

// importSession stores the transcript as a session in its profile, with no parent and no title yet, which attachParents and importTitle
// give it once every session of the import is stored. Like upstream's _import_session_row, it leaves out what ties the row to where it
// ran: the chat route (session key, chat, chat type, thread and display name), the origin unless it names the conversation of another
// agent the session was imported from, the last activity, the rewind count, the approvals setting and the process that runs it, so an
// imported row never takes over a live chat route or looks recently active. A cost that is no finite number is stored as none, a billed
// cost the calls never carried stays none, a start outside the trust window is stored as now, an end outside it as the latest time the
// session shows inside it, and the auto archive only on an archived session. Its project is the one project given, a project this
// computer keeps or empty text for a session taken out of every project, and the last message a branch copied follows the messages to
// their new row ids
func (st *store) importSession(ctx context.Context, tx *sql.Tx, t *sessionsv1.Transcript, project any) error {
	s := t.GetSession()
	id := s.GetId()
	source := cmp.Or(s.GetSource(), importSource)
	started := now()
	if at, ok := trustedSeconds(s.GetCreated()); ok {
		started = at
	}
	var ended, read, origin any
	if s.GetEnded() != nil {
		ended = importedEnd(t, started)
	}
	if at, ok := trustedSeconds(s.GetRead()); ok {
		read = at
	}
	if _, ok := sessions.ImportedOf(t); ok {
		origin = s.GetPeer().GetOrigin()
	}
	usage := s.GetUsage()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, subagent_id,
		transcript_path, account, effort, speed, route_from, user_id, origin_json, model, model_config, started_at, ended_at, end_reason,
		api_call_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, cwd, git_branch, git_repo_root,
		billing_provider, billing_base_url, billing_mode, estimated_cost_usd, actual_cost_usd, cost_status, cost_source, pricing_version, project_id,
		archived, auto_archived, pinned, hidden, last_read_at)
		VALUES (?, ?, ?, ?, ?, '', ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''),
		?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''),
		NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?)`,
		id, s.GetProfile(), source, cmp.Or(s.GetSurface(), source), st.self(), id, s.GetSubagentId(), s.GetTranscriptPath(), s.GetAccount(),
		s.GetEffort(), s.GetSpeed(), s.GetRouteFrom(), s.GetPeer().GetUserId(), origin, s.GetModel(), s.GetModelConfig(), started, ended,
		s.GetEndReason(), usage.GetApiCalls(), usage.GetInput(), usage.GetOutput(), usage.GetCacheRead(), usage.GetCacheWrite(),
		usage.GetReasoning(), s.GetDirectory(), s.GetGitBranch(), s.GetGitRoot(), s.GetProvider(), s.GetBaseUrl(), s.GetBillingMode(),
		finiteOrNone(usage.GetEstimatedCost()), billedOrNone(usage), usage.GetCostStatus(), usage.GetCostSource(),
		usage.GetPricingVersion(), project, boolInt(s.GetArchived()), boolInt(s.GetAutoArchived() && s.GetArchived()), boolInt(s.GetPinned()),
		boolInt(s.GetHidden()), read); err != nil {
		return err
	}
	var forkAfter int64
	for _, m := range t.GetMessages() {
		copied := proto.Clone(m).(*sessionsv1.Message)
		was := copied.GetId()
		copied.Id = 0
		if _, ok := trustedSeconds(copied.GetTime()); !ok {
			copied.Time = nil
		}
		if spent := copied.GetSpent(); spent != nil {
			spent.EstimatedCost, spent.ActualCost = finiteCost(spent.GetEstimatedCost()), finiteCost(spent.GetActualCost())
		}
		if err := insert(ctx, tx, id, copied); err != nil {
			return err
		}
		if was > 0 && was <= s.GetForkAfterRowId() {
			forkAfter = max(forkAfter, copied.GetId())
		}
		if err := importReactions(ctx, tx, id, copied); err != nil {
			return err
		}
	}
	if err := recount(ctx, tx, id); err != nil {
		return err
	}
	// The recency of the row is its latest message, the time an append stamps on a live session, so an imported session lists where its
	// conversation last moved, as upstream reads the recency of a row whose activity an import left unset. Without messages it stays unset
	// and the start stands in
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = (SELECT MAX(timestamp) FROM messages WHERE session_id = ?1)
		WHERE id = ?1`, id); err != nil {
		return err
	}
	if forkAfter > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET fork_after_row_id = ? WHERE id = ?`, forkAfter, id); err != nil {
			return err
		}
	}
	if t.GetSystemPrompt() != "" {
		if err := storePrompt(ctx, tx, id, t.GetSystemPrompt(), t.GetTools()); err != nil {
			return err
		}
	}
	return nil
}

// importReactions stores the reactions of a restored message, which insert gave its row id, in list order. The table keeps one reaction
// for each author on a message, so a later reaction of an author replaces an earlier one, and a reaction with no emoji, an author's
// cleared mark, is left out. A reaction keeps its time when the store trusts it and takes now otherwise
func importReactions(ctx context.Context, tx *sql.Tx, session string, m *sessionsv1.Message) error {
	for _, r := range m.GetReactions() {
		if strings.TrimSpace(r.GetEmoji()) == "" {
			continue
		}
		at := now()
		if given, ok := trustedSeconds(r.GetAt()); ok {
			at = given
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_reactions WHERE message_id = ? AND author = ?`, m.GetId(), r.GetAuthor()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?, ?, ?, ?, ?, ?)`,
			m.GetId(), session, r.GetAuthor(), r.GetEmoji(), at, boolInt(r.GetSeen())); err != nil {
			return err
		}
	}
	return nil
}

// attachParents links each imported session, given parents first, to the session it came from (upstream _attach_import_parents): when
// that session is stored in the same profile and the link closes no loop of parents. A relation outside the vocabulary is read from the
// parent: a continuation when the parent ended for compression, a fork otherwise. A continuation joins the conversation of its parent. It
// returns how many sessions named a parent they were left without, which stay sessions of their own. Only the link that would close a loop
// is dropped, so the sessions after it still link to the session that now starts the loop
func attachParents(ctx context.Context, tx *sql.Tx, imported []*sessionsv1.Transcript) (int, error) {
	detached := 0
	for _, t := range imported {
		s := t.GetSession()
		parent := strings.TrimSpace(s.GetParentId())
		if parent == "" {
			continue
		}
		var profile, conversation, ended string
		err := tx.QueryRowContext(ctx, `SELECT profile, conversation_id, COALESCE(end_reason, '') FROM sessions WHERE id = ?`, parent).
			Scan(&profile, &conversation, &ended)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			detached++
			continue
		case err != nil:
			return 0, err
		case profile != s.GetProfile():
			detached++
			continue
		}
		loops, err := closesLoop(ctx, tx, s.GetId(), parent)
		if err != nil {
			return 0, err
		}
		if loops {
			detached++
			continue
		}
		relation := s.GetRelation()
		if !slices.Contains(sessions.Relations, relation) {
			relation = sessions.RelationFork
			if ended == sessions.EndCompression {
				relation = sessions.RelationContinuation
			}
		}
		if relation != sessions.RelationContinuation {
			conversation = s.GetId()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET parent_session_id = ?, relation = ?, conversation_id = ? WHERE id = ?`, parent,
			relation, conversation, s.GetId()); err != nil {
			return 0, err
		}
	}
	return detached, nil
}

// closesLoop reports whether linking the session to the parent would close a loop of parents: whether the walk up from the parent meets
// the session or passes a session twice (upstream _would_create_cycle). The walk reads the links stored so far, the links this import made
// among them
func closesLoop(ctx context.Context, tx *sql.Tx, session, parent string) (bool, error) {
	seen := map[string]bool{session: true}
	for current := parent; current != ""; {
		if seen[current] {
			return true, nil
		}
		seen[current] = true
		var next sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT parent_session_id FROM sessions WHERE id = ?`, current).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		current = next.String
	}
	return false, nil
}

// importTitle gives an imported session its title with its source, a user title when the transcript names no source or one outside the
// vocabulary, as upstream imports the title and leaves its source out. A title another session of the profile holds and keeps makes the
// session take the next free form of it, and every other refusal refuses the import
func (st *store) importTitle(ctx context.Context, tx *sql.Tx, t *sessionsv1.Transcript) error {
	s := t.GetSession()
	title := s.GetTitle()
	if title == "" {
		return nil
	}
	source := s.GetTitleSource()
	if sessions.TitleRank(source) < 0 {
		source = sessions.TitleUser
	}
	stored, err := st.setTitle(ctx, tx, s.GetId(), title, source)
	if _, taken := errors.AsType[*sessions.TitleConflict](err); taken && stored == "" {
		// A conversation of another agent first takes its title with the end of its own id, as upstream's import_foreign_history gives
		// unrelated conversations of one title room, so it joins no numbered titles of a lineage it is not part of
		id := s.GetId()
		if _, foreign := sessions.ImportedOf(t); foreign && utf8.RuneCountInString(title)+15 <= sessions.MaxTitle {
			title = title + " (" + id[max(0, len(id)-12):] + ")"
			stored, err = st.setTitle(ctx, tx, id, title, source)
			if _, taken := errors.AsType[*sessions.TitleConflict](err); !taken || stored != "" {
				return err
			}
		}
		next, err := nextTitle(ctx, tx, s.GetProfile(), title)
		if err != nil {
			return err
		}
		_, err = st.setTitle(ctx, tx, s.GetId(), next, source)
		return err
	}
	return err
}

// finiteOrNone returns a REAL column as upstream's _import_float_or_finite stores it: the number when it is finite, and NULL otherwise
func finiteOrNone(value float64) any {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return value
}

// billedOrNone returns the billed cost column as upstream's _import_float_or_finite stores it: NULL while the calls carried no billed
// figure, so a missing cost stays missing, and otherwise the figure when it is finite and NULL when it is not
func billedOrNone(usage *sessionsv1.Usage) any {
	if !usage.GetBilled() && usage.GetActualCost() == 0 {
		return nil
	}
	return finiteOrNone(usage.GetActualCost())
}

// finiteCost returns a cost a message keeps in its payload: the number when it is finite, and 0, no cost, otherwise, so no export or read
// of the message meets a number JSON can't hold
func finiteCost(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// trustedSeconds returns a time a transcript gives as Unix seconds, and whether the store trusts it. The whole seconds are checked first,
// so a time far outside the trust window, such as one past the year 2262, never reaches a count of nanoseconds that would wrap into it
func trustedSeconds(at *timestamppb.Timestamp) (float64, bool) {
	if at == nil || !sessions.Trusted(float64(at.GetSeconds())) {
		return 0, false
	}
	given := seconds(at.AsTime())
	return given, sessions.Trusted(given)
}

// importedEnd returns when an imported session that ended stays ended: its end when the store trusts it, and otherwise the latest time
// inside the trust window that the session shows, its start or a message, so the row never holds an end that was never real and the
// session still reads as ended, the way a restore reads such an end
func importedEnd(t *sessionsv1.Transcript, started float64) float64 {
	if at, ok := trustedSeconds(t.GetSession().GetEnded()); ok {
		return at
	}
	latest := started
	for _, m := range t.GetMessages() {
		if at, ok := trustedSeconds(m.GetTime()); ok {
			latest = max(latest, at)
		}
	}
	return latest
}
