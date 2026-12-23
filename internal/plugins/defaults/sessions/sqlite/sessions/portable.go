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

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Export returns complete transcripts for matching sessions, ordered by activity, start time, and ID descending.
// Hidden sessions are excluded unless IncludeHidden is set or explicit IDs are requested. With Lineage, each compression
// chain is returned root to tip; with Merged, each chain is collapsed into one transcript.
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

// lineageTranscript merges ordered compression-chain segments into a single transcript using the tip's metadata.
func lineageTranscript(segments []*sessionsv1.Transcript) *sessionsv1.Transcript {
	tip := segments[len(segments)-1]
	out := &sessionsv1.Transcript{Session: tip.GetSession(), SystemPrompt: tip.GetSystemPrompt(), Tools: tip.GetTools(), Row: tip.GetRow()}
	for _, segment := range segments {
		out.Segments = append(out.Segments, segment.GetSession().GetId())
		out.Messages = append(out.Messages, segment.GetMessages()...)
	}
	return out
}

// exported reads a complete session transcript including backup fields, messages with reactions, prompt, tools, and raw row.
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

// storedRow serializes all columns of a session row as a JSON object, mapping NULL and non-finite floats to null.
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

// importSource is the default source assigned to imported transcripts without a source.
const importSource = "import"

// Import writes transcripts into the store in one transaction, binding history ownership to the host owner,
// skipping already stored or previously imported foreign sessions, linking parent chains, and reopening compression orphans.
func (s *store) Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error) {
	subject, err := authority.HostOwner()
	if err != nil {
		return nil, err
	}
	// Extract foreign-import metadata and valid project filings before the transaction so retries see the original inputs.
	foreign := map[*sessionsv1.Transcript]*sessions.Imported{}
	filed := map[*sessionsv1.Transcript]any{}
	for _, t := range transcripts {
		if t.GetSession() == nil {
			return nil, errors.New("import failed: a transcript has no session metadata")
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
			// Preserve explicit detachment as an empty project ID.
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
				return fmt.Errorf("failed to import session %s: %w", session.GetId(), err)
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
		// Assign titles after parent links are attached so continuations can inherit ancestor titles.
		for _, transcript := range imported {
			if err := s.importTitle(ctx, tx, transcript); err != nil {
				return fmt.Errorf("failed to import session %s: %w", transcript.GetSession().GetId(), err)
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

// mint assigns default profiles and generates unique IDs for sessions missing an ID or colliding across profiles,
// updating parent and conversation references to match any renamed IDs.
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

// heldImport returns the earliest imported session ID in profile matching the same foreign agent and origin ID or path.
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

// importSession inserts an imported session and its messages without binding live routing, activity, or ownership fields.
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
		archived, auto_archived, pinned, hidden, approval_mode, last_read_at)
		VALUES (?, ?, ?, ?, ?, '', ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''),
		?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''),
		NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?)`,
		id, s.GetProfile(), source, cmp.Or(s.GetSurface(), source), st.self(), id, s.GetSubagentId(), s.GetTranscriptPath(), s.GetAccount(),
		s.GetEffort(), s.GetSpeed(), s.GetRouteFrom(), s.GetPeer().GetUserId(), origin, s.GetModel(), s.GetModelConfig(), started, ended,
		s.GetEndReason(), usage.GetApiCalls(), usage.GetInput(), usage.GetOutput(), usage.GetCacheRead(), usage.GetCacheWrite(),
		usage.GetReasoning(), s.GetDirectory(), s.GetGitBranch(), s.GetGitRoot(), s.GetProvider(), s.GetBaseUrl(), s.GetBillingMode(),
		finiteOrNone(usage.GetEstimatedCost()), billedOrNone(usage), usage.GetCostStatus(), usage.GetCostSource(),
		usage.GetPricingVersion(), project, boolInt(s.GetArchived()), boolInt(s.GetAutoArchived() && s.GetArchived()), boolInt(s.GetPinned()),
		boolInt(s.GetHidden()), importedMode(s.GetApprovalMode()), read); err != nil {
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
	// Derive last_activity_at from the latest message timestamp so imported sessions sort by conversation activity.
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

// importReactions inserts message reactions in list order, keeping the latest per author and omitting cleared entries.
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

// attachParents links imported sessions to existing parents in the same profile when acyclic, returning the count of detached sessions.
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

// closesLoop reports whether linking session to parent would create a cycle in parent_session_id.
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

// importTitle sets the title on an imported session, defaulting unknown sources to user and disambiguating title collisions.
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
		// Disambiguate foreign sessions with an ID suffix before falling back to numbered lineage titles.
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

// finiteOrNone returns value when finite, or nil for NaN and Inf.
func finiteOrNone(value float64) any {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return value
}

// billedOrNone returns the billed cost when present and finite, or nil when unbilled or non-finite.
func billedOrNone(usage *sessionsv1.Usage) any {
	if !usage.GetBilled() && usage.GetActualCost() == 0 {
		return nil
	}
	return finiteOrNone(usage.GetActualCost())
}

// finiteCost returns value when finite, or 0 for non-finite values.
func finiteCost(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// trustedSeconds converts a timestamp to Unix seconds if it falls within the trusted window, checking whole seconds first to avoid nanosecond overflow.
func trustedSeconds(at *timestamppb.Timestamp) (float64, bool) {
	if at == nil || !sessions.Trusted(float64(at.GetSeconds())) {
		return 0, false
	}
	given := seconds(at.AsTime())
	return given, sessions.Trusted(given)
}

// importedEnd returns the trusted end timestamp for an ended import, falling back to the latest trusted session or message timestamp.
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

// importedMode returns the approval mode an imported session keeps. Only manual is kept: it never asks less than a profile's own mode
// does, while smart and off would let a transcript brought in from elsewhere decide that this computer runs commands without asking.
func importedMode(mode string) string {
	if mode == approvalsconfig.Manual {
		return mode
	}
	return ""
}
