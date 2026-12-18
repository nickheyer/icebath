package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Receipted session mutations and prepare-phase validation for authority commands
// (delete, rewind, import, and metadata updates; policy commands live in picks.go and publish.go).

// change is a validated Mutation with canonicalized command, receipt key/digest, and pre-resolved import project IDs.
type change struct {
	authority.Mutation
	command     authority.Command
	key, digest string
	filed       map[string]any
}

// mutationRow holds the session counters and archived flag read during mutation validation.
type mutationRow struct {
	found      bool
	revision   authority.Revision
	generation authority.Generation
	archived   bool
}

// prepareChange validates the mutation request without store access, parses the canonicalized payload,
// computes the receipt key/digest, and resolves import project filings when within ImportMaxSessions.
func (s *store) prepareChange(mutation authority.Mutation) (change, error) {
	if err := mutation.Check(); err != nil {
		return change{}, err
	}
	text, err := authority.CanonicalObject(mutation.Command.Payload())
	if err != nil {
		return change{}, err
	}
	payload, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return change{}, fault.Refuse(fault.ReasonInvalidParams, "payload", "payload does not round-trip from JSON")
	}
	command, err := authority.ParseMutation(mutation.Command.Operation(), payload)
	if err != nil {
		return change{}, err
	}
	key, digest, err := mutation.Key()
	if err != nil {
		return change{}, err
	}
	return change{Mutation: mutation, command: command, key: key, digest: digest, filed: s.importFiled(command)}, nil
}

// importFiled maps imported session IDs to active project IDs (or "" for explicit detachment) when within ImportMaxSessions.
func (s *store) importFiled(command authority.Command) map[string]any {
	imported, ok := command.(authority.Import)
	if !ok || len(imported.Sessions) > sessions.ImportMaxSessions {
		return nil
	}
	filed := map[string]any{}
	for _, entry := range imported.Sessions {
		object, ok := entry.(*jsonx.Object)
		if !ok {
			continue
		}
		id, _ := object.Value("id").(string)
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		project, text := object.Value("project_id").(string)
		switch trimmed := strings.TrimSpace(project); {
		case text && project == "":
			// Preserve explicit detachment (empty project_id).
			filed[id] = ""
		case trimmed != "" && s.registry.Filed(trimmed):
			filed[id] = trimmed
		}
	}
	return filed
}

// rewrites reports whether the command mutates or removes transcripts and requires transcriptPatience.
func (c change) rewrites() bool {
	switch c.command.Operation() {
	case authority.OperationCompress, authority.OperationBranch, authority.OperationReset, authority.OperationRewind,
		authority.OperationImport, authority.OperationDelete:
		return true
	}
	return false
}

// writeChange runs fn inside a write transaction with appropriate lock patience.
func (s *store) writeChange(ctx context.Context, c change, fn func(tx *sql.Tx) error) error {
	if c.rewrites() {
		return s.writeWithin(ctx, transcriptPatience, fn)
	}
	return s.write(ctx, fn)
}

// readMutationRow loads runtime counters and archived status for session, returning found=false if absent.
func readMutationRow(ctx context.Context, q querier, session string) (mutationRow, error) {
	var row mutationRow
	var revision, generation int64
	err := q.QueryRowContext(ctx, `SELECT runtime_revision, runtime_generation, archived <> 0 FROM sessions WHERE id = ?`, session).
		Scan(&revision, &generation, &row.archived)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return mutationRow{}, nil
	case err != nil:
		return mutationRow{}, err
	}
	row.found, row.revision, row.generation = true, authority.Revision(revision), authority.Generation(generation)
	return row, nil
}

// mutationChecks validates epoch fencing, receipt replay/conflict, session existence, revision,
// generation, delete lineage, and guard refusal inside the write transaction.
func (s *store) mutationChecks(ctx context.Context, tx *sql.Tx, epoch authority.Epoch, c change, owner *authority.OwnerRule) (mutationRow,
	map[string]any, error) {
	if err := s.fence(ctx, tx, epoch); err != nil {
		return mutationRow{}, nil, err
	}
	stored, found, err := replayReceipt(ctx, tx, c.key, c.digest)
	if err != nil {
		return mutationRow{}, nil, err
	}
	if found {
		result, err := receiptResult(stored)
		return mutationRow{}, result, err
	}
	row, err := readMutationRow(ctx, tx, c.Session)
	if err != nil {
		return mutationRow{}, nil, err
	}
	operation := c.command.Operation()
	switch {
	case !row.found && operation != authority.OperationImport:
		return mutationRow{}, nil, fault.Refuse(fault.ReasonNotFound, "session_id", "no session with this id")
	case row.revision != c.Revision:
		return mutationRow{}, nil, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "session changed after revision was read")
	case c.Generation != nil && (!row.found || row.generation != *c.Generation):
		return mutationRow{}, nil, fault.Refuse(fault.ReasonStaleGeneration, "expected_generation", "a turn started after generation was read")
	}
	if c.Guard != nil {
		// Validate delete lineage before checking the runtime owner's guard verdict.
		if operation == authority.OperationDelete {
			if _, err := deleteTargets(ctx, tx, c.Session, owner); err != nil {
				return mutationRow{}, nil, err
			}
		}
		return mutationRow{}, nil, c.Guard.Refusal()
	}
	return row, nil, nil
}

// PrepareMutation validates mutation preconditions and returns either a LocalSnapshot for commit
// preparation or a replayed Mutated receipt on exact retry.
func (s *store) PrepareMutation(ctx context.Context, epoch authority.Epoch, request authority.MutationRequest) (*authority.LocalSnapshot,
	*authority.Mutated, error) {
	c, err := s.prepareChange(authority.Mutation{MutationRequest: request})
	if err != nil {
		return nil, nil, typed(err, request.Session)
	}
	var snapshot *authority.LocalSnapshot
	var replayed *authority.Mutated
	err = s.write(ctx, func(tx *sql.Tx) error {
		snapshot, replayed = nil, nil
		_, result, err := s.mutationChecks(ctx, tx, epoch, c, nil)
		switch {
		case err != nil:
			return err
		case result != nil:
			replayed = &authority.Mutated{Result: result, Replayed: true}
			return nil
		}
		local, _, err := s.localSnapshot(ctx, tx, request.Session)
		if err != nil {
			return err
		}
		// Check conversation idleness (including queued input) before branching.
		if c.command.Operation() == authority.OperationBranch {
			if err := s.requireIdle(ctx, tx, sessionAndTarget(request.Session, local.Target)...); err != nil {
				return err
			}
		}
		snapshot = &local
		return nil
	})
	if err != nil {
		return nil, nil, typed(err, request.Session)
	}
	return snapshot, replayed, nil
}

// Mutate validates and applies one authority command with its retry receipt in a single transaction,
// advancing modified session revisions and notifying watchers and delete/archive hooks after commit.
func (s *store) Mutate(ctx context.Context, epoch authority.Epoch, mutation authority.Mutation) (authority.Mutated, error) {
	c, err := s.prepareChange(mutation)
	if err != nil {
		return authority.Mutated{}, typed(err, mutation.Session)
	}
	var out authority.Mutated
	var done applied
	// removed tracks deleted targets and orphaned children; archived tracks newly archived sessions by profile.
	var removed *removal
	var archived map[string][]string
	err = s.writeChange(ctx, c, func(tx *sql.Tx) error {
		out, done, removed, archived = authority.Mutated{}, applied{}, nil, nil
		row, result, err := s.mutationChecks(ctx, tx, epoch, c, c.Owner)
		switch {
		case err != nil:
			return err
		case result != nil:
			out = authority.Mutated{Result: result, Replayed: true}
			return nil
		}
		control, err := s.historyWrite(ctx, tx, c)
		if err != nil {
			return err
		}
		if done, removed, err = s.applyAction(ctx, tx, c, control); err != nil {
			return err
		}
		revised := slices.Compact(slices.Sorted(slices.Values(done.revised)))
		var gone *authority.Gone
		switch {
		case removed != nil:
			gone = &authority.Gone{Sessions: slices.Clone(removed.targets), Reason: authority.GoneDelete}
		case archives(c.command) && row.found && !row.archived:
			members := revised
			if len(members) == 0 {
				members = []string{c.Session}
			}
			gone = &authority.Gone{Sessions: slices.Clone(members), Reason: authority.GoneArchive}
			if archived, err = profilesOf(ctx, tx, members); err != nil {
				return err
			}
		}
		for _, id := range revised {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id); err != nil {
				return err
			}
		}
		result, err = mutationResult(ctx, tx, c, done.fields)
		if err != nil {
			return err
		}
		if err := storeMutationReceipt(ctx, tx, c.key, c.Session, c.digest, result); err != nil {
			return err
		}
		out = authority.Mutated{Result: result, Gone: gone}
		return nil
	})
	if err != nil {
		return authority.Mutated{}, typed(err, mutation.Session)
	}
	switch {
	case out.Replayed:
	case removed != nil:
		s.gone(ctx, removed.targets, removed.orphans, removed.byProfile, c.Session)
	default:
		done.announce(s)
		if len(archived) > 0 {
			s.deleted(ctx, archived, "archive", "")
		}
	}
	return out, nil
}

// archives reports whether command sets archived to true.
func archives(command authority.Command) bool {
	switch c := command.(type) {
	case authority.Archive:
		return c.Archived
	case authority.Sidebar:
		return c.Archived != nil && *c.Archived
	}
	return false
}

// historyWrite applies ClaimHistory authorization before the command or extracts ImportControl for imports.
func (s *store) historyWrite(ctx context.Context, tx *sql.Tx, c change) (*authority.ImportControl, error) {
	var claim *authority.ClaimHistory
	switch h := c.History.(type) {
	case authority.ClaimHistory:
		claim = &h
	case *authority.ClaimHistory:
		claim = h
	case authority.ImportControl:
		return &h, nil
	case *authority.ImportControl:
		return h, nil
	}
	if claim == nil {
		return nil, nil
	}
	allowed, err := authorizeHistory(ctx, tx, claim.Actor, c.Session, true, c.Owner)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "session has no history to claim")
	}
	return nil, nil
}

// mutationResult builds the stored receipt map containing session_id, revision, execution_generation,
// operation, and any command-specific result fields. It also records expected_revision (and expected_generation
// when provided) so a retry omitting the fence can read back the original fence and match the first attempt's
// digest after the committed change has advanced the session revision.
func mutationResult(ctx context.Context, tx *sql.Tx, c change, fields map[string]any) (map[string]any, error) {
	var revision, generation any
	var stored, turn int64
	err := tx.QueryRowContext(ctx, `SELECT runtime_revision, runtime_generation FROM sessions WHERE id = ?`, c.Session).Scan(&stored, &turn)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		revision = int64(c.Revision) + 1
		if c.Generation != nil {
			generation = int64(*c.Generation)
		}
	case err != nil:
		return nil, err
	default:
		revision, generation = stored, turn
	}
	result := map[string]any{"session_id": c.Session, "revision": revision, "execution_generation": generation, "operation": c.command.Operation(),
		"expected_revision": int64(c.Revision)}
	if c.Generation != nil {
		result["expected_generation"] = int64(*c.Generation)
	}
	maps.Copy(result, fields)
	return result, nil
}

// removal records deleted targets, orphaned descendant sessions, and deleted IDs grouped by profile.
type removal struct {
	targets, orphans []string
	byProfile        map[string][]string
}

// applyAction dispatches the parsed authority command inside the mutation transaction.
func (s *store) applyAction(ctx context.Context, tx *sql.Tx, c change, control *authority.ImportControl) (applied, *removal, error) {
	session := c.Session
	switch command := c.command.(type) {
	case authority.Compress:
		out, err := s.compressIn(ctx, tx, session, c.Prepared)
		return out, nil, err
	case authority.Branch:
		out, err := s.branchIn(ctx, tx, session, command, c.Prepared)
		return out, nil, err
	case authority.Reset:
		out, err := s.resetIn(ctx, tx, session)
		return out, nil, err
	case authority.Delete:
		return s.applyDelete(ctx, tx, c, command)
	case authority.Rewind:
		out, err := s.rewindInTransaction(ctx, tx, session, command)
		return out, nil, err
	case authority.Import:
		out, err := s.importInTransaction(ctx, tx, session, command, control, c.Owner, c.filed)
		return out, nil, err
	case authority.Rename, authority.Archive, authority.Sidebar:
		out, err := s.applyMetadata(ctx, tx, session, command.Payload())
		return out, nil, err
	}
	if policyOperation(c.command.Operation()) {
		out, err := s.policyIn(ctx, tx, session, c.command, c.Prepared)
		return out, nil, err
	}
	return applied{}, nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "unknown session mutation operation")
}

// applyDelete deletes the session and its reachable subtree inside the mutation transaction,
// checking pinned/live constraints and retiring hosted documents for candidate cleanup.
func (s *store) applyDelete(ctx context.Context, tx *sql.Tx, c change, command authority.Delete) (applied, *removal, error) {
	walked, err := deleteTargets(ctx, tx, c.Session, c.Owner)
	if err != nil {
		return applied{}, nil, err
	}
	orphans, byProfile, err := removing(ctx, tx, walked)
	if err != nil {
		return applied{}, nil, err
	}
	keepPinned := command.KeepPinned != nil && *command.KeepPinned
	targets, err := s.deleteInTransaction(ctx, tx, c.Session, s.deleteRoot(c.Session, c.MediaRoot, byProfile), keepPinned, c.Owner)
	if err != nil {
		return applied{}, nil, err
	}
	return applied{fields: map[string]any{"deleted_ids": listOf(targets)}}, &removal{targets: targets, orphans: orphans, byProfile: byProfile}, nil
}

// deleteRoot returns given if non-empty, otherwise the retained media root for session's profile.
func (s *store) deleteRoot(session, given string, byProfile map[string][]string) string {
	if given != "" {
		return given
	}
	return s.rootOf(byProfile, session)
}

// applyMetadata applies rename, archive, and sidebar updates across the session's conversation
// after verifying ownership on every segment.
func (s *store) applyMetadata(ctx context.Context, tx *sql.Tx, session string, payload map[string]any) (applied, error) {
	scope, err := lineage(ctx, tx, session)
	if err != nil {
		return applied{}, err
	}
	for _, member := range scope {
		if err := s.check(ctx, tx, member, false); err != nil {
			return applied{}, err
		}
	}
	var changed []string
	add := func(ids ...string) {
		for _, id := range ids {
			if !slices.Contains(changed, id) {
				changed = append(changed, id)
			}
		}
	}
	set := func(assignments string, args ...any) error {
		for _, chunk := range chunks(scope) {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+assignments+` WHERE id IN (`+marks(len(chunk))+`)`,
				append(slices.Clone(args), strings2any(chunk)...)...); err != nil {
				return err
			}
		}
		return nil
	}
	fields := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(payload)) {
		value := payload[key]
		switch key {
		case "system_prompt":
			if value == "" {
				value = nil
			}
			if err := mergeConfig(ctx, tx, session, map[string]any{authority.APISystemPrompt: value}); err != nil {
				return applied{}, err
			}
			// Only the command digest needs the prompt, so its contents stay out of the receipt result.
			add(session)
		case "end_reason":
			reason, _ := value.(string)
			if !sessions.Boundary(reason) && reason != sessions.EndImported && !sessions.IsLedger(reason) {
				return applied{}, fault.Refuse(fault.ReasonInvalidParams, "end_reason", "The end reason is not a valid way to end a conversation.")
			}
			if _, err := endSession(ctx, tx, session, reason); err != nil {
				return applied{}, err
			}
			add(session)
		case "title":
			title, _ := value.(string)
			if fields[key], err = s.renameOn(ctx, tx, session, title, scope, add); err != nil {
				return applied{}, err
			}
		case "project_membership":
			membership, err := authority.ParseProjectMembership(value)
			if err != nil {
				return applied{}, err
			}
			var project any
			if stored := membership.Stored(); stored != nil {
				project = *stored
			}
			if err := set(`project_id = ?`, project); err != nil {
				return applied{}, err
			}
			add(scope...)
			fields["project_membership"], fields["project_id"] = membership.Wire(), project
		case "archived", "hidden", "pinned", "unread":
			on, _ := value.(bool)
			switch {
			case key == "unread" && on:
				err = set(`last_read_at = 0`)
			case key == "unread":
				err = set(`last_read_at = ?`, now())
			case key == "archived":
				err = set(`archived = ?, auto_archived = 0`, boolInt(on))
			default:
				err = set(key+` = ?`, boolInt(on))
			}
			if err != nil {
				return applied{}, err
			}
			add(scope...)
			// Explicit archive clears the Bot Session title so the next message creates a fresh Bot Session.
			if key == "archived" && on {
				held, err := retireBotChat(ctx, tx, session)
				if err != nil {
					return applied{}, err
				}
				add(held...)
			}
			fields[key] = on
		}
	}
	touched := append([]string{session}, slices.DeleteFunc(slices.Clone(changed), func(id string) bool { return id == session })...)
	return applied{revised: changed, fields: fields, touched: touched}, nil
}

// renameOn updates the title on the compression chain tip, clearing across the conversation when empty.
func (s *store) renameOn(ctx context.Context, tx *sql.Tx, session, title string, scope []string, add func(ids ...string)) (any, error) {
	tip, err := tipOn(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	written, err := s.userTitle(ctx, tx, tip, title)
	if err != nil {
		return nil, err
	}
	add(written...)
	if len(written) > 0 {
		add(scope...)
		clean, err := sessions.SanitizeTitle(title)
		if err != nil {
			return nil, err
		}
		// Untitled tips inherit an ancestor's title in listings, so clearing removes titles across the conversation.
		if clean == "" {
			for _, member := range scope {
				more, err := s.userTitle(ctx, tx, member, title)
				if err != nil {
					return nil, err
				}
				add(more...)
			}
		}
	}
	var stored sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ?`, tip).Scan(&stored); err != nil {
		return nil, err
	}
	if !stored.Valid {
		return nil, nil
	}
	return stored.String, nil
}

// userTitle sets title on session id with user precedence, returning modified session IDs.
func (s *store) userTitle(ctx context.Context, tx *sql.Tx, id, title string) ([]string, error) {
	stored, err := sessionStored(ctx, tx, id)
	if err != nil || !stored {
		return nil, err
	}
	var freed string
	if clean, err := sessions.SanitizeTitle(title); err == nil && clean != "" {
		if freed, err = titleHolderOf(ctx, tx, id, clean); err != nil {
			return nil, err
		}
	}
	if _, err := s.setTitle(ctx, tx, id, title, sessions.TitleUser); err != nil {
		return nil, err
	}
	if freed != "" {
		return []string{freed, id}, nil
	}
	return []string{id}, nil
}

// rewindInTransaction rewinds the local conversation transcript back to target_message_id,
// preserving compaction handoff context when requested and advancing runtime_generation.
func (s *store) rewindInTransaction(ctx context.Context, tx *sql.Tx, session string, command authority.Rewind) (applied, error) {
	physical := session
	receipt, found, err := fullReceipt(ctx, tx, session)
	if err != nil {
		return applied{}, err
	}
	if found {
		if physical, err = validTip(ctx, tx, receipt); err != nil {
			return applied{}, err
		}
	}
	both := sessionAndTarget(session, physical)
	if err := s.requireIdle(ctx, tx, both...); err != nil {
		return applied{}, err
	}
	var role string
	err = tx.QueryRowContext(ctx, `SELECT role FROM messages WHERE id = ? AND session_id = ? AND active = 1`, command.Target, physical).Scan(&role)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return applied{}, err
	}
	if err != nil || role != "user" {
		summarized, err := summarizedByCompaction(ctx, tx, physical, command.Target)
		if err != nil {
			return applied{}, err
		}
		if summarized {
			return applied{}, fault.Refuse(fault.ReasonInvalidParams, "target_message_id", authority.CompactedTargetDetail)
		}
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "target_message_id", "target user message is no longer in session history")
	}
	// Check transcript guards (summary lock, turn lease, compression closure) after validating the target.
	if err := s.ledgerGuards(ctx, tx, physical); err != nil {
		return applied{}, err
	}
	target, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ? AND session_id = ?`, command.Target,
		physical))
	if err != nil {
		return applied{}, err
	}
	handoff, turn := turnOf(target)
	preserve := command.PreserveHandoff != nil && *command.PreserveHandoff
	switch {
	case preserve && turn == nil:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "target_message_id", "rewind target is not a user-originated turn")
	case preserve && handoff == nil:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "preserve_compaction_handoff",
			"preserve_compaction_handoff requires an active composite carrier")
	}
	keep := handoff != nil && turn != nil
	rewound, err := takeBack(ctx, tx, physical, target.GetId(), target.GetId())
	if err != nil {
		return applied{}, err
	}
	var replacement any
	if keep {
		if err := insert(ctx, tx, physical, handoff); err != nil {
			return applied{}, err
		}
		replacement = handoff.GetId()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, physical); err != nil {
		return applied{}, err
	}
	if err := keepNotes(ctx, tx, physical, target.GetId()); err != nil {
		return applied{}, err
	}
	if err := recount(ctx, tx, physical); err != nil {
		return applied{}, err
	}
	var head sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM messages WHERE session_id = ? AND active = 1`, physical).Scan(&head); err != nil {
		return applied{}, err
	}
	shown, err := typedTarget(target, turn)
	if err != nil {
		return applied{}, err
	}
	if _, err := bumpGeneration(ctx, tx, session); err != nil {
		return applied{}, err
	}
	var newest any
	if head.Valid {
		newest = head.Int64
	}
	return applied{revised: both, touched: slices.Clone(both), fields: map[string]any{"rewound_count": int64(len(rewound)),
		"target_message": shown, "new_head_id": newest, "replacement_message_id": replacement}}, nil
}

// typedTarget serializes the rewound target message as protojson with the user's typed prompt text.
func typedTarget(target, turn *sessionsv1.Message) (map[string]any, error) {
	shown := proto.Clone(target).(*sessionsv1.Message)
	if turn != nil {
		shown.Text, shown.Sent = turn.GetText(), ""
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(shown)
	if err != nil {
		return nil, err
	}
	object, ok := storedMap(string(data))
	if !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "target_message", "target message cannot be represented as a JSON object")
	}
	return object, nil
}

// summarizedByCompaction reports whether message was folded or moved out of physical by compaction.
func summarizedByCompaction(ctx context.Context, q querier, physical string, message int64) (bool, error) {
	var session, role string
	var active, compacted int
	err := q.QueryRowContext(ctx, `SELECT session_id, role, active, compacted FROM messages WHERE id = ?`, message).Scan(&session, &role, &active,
		&compacted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case role != "user":
		return false, nil
	case session == physical:
		return active == 0 && compacted == 1, nil
	case active != 1 && compacted != 1:
		return false, nil
	}
	members, err := lineage(ctx, q, physical)
	if err != nil {
		return false, err
	}
	return slices.Contains(members, session), nil
}

// importInTransaction validates and imports a batch of exported sessions inside the mutation transaction.
func (s *store) importInTransaction(ctx context.Context, tx *sql.Tx, session string, command authority.Import, control *authority.ImportControl,
	rule *authority.OwnerRule, filed map[string]any) (applied, error) {
	if len(command.Sessions) > sessions.ImportMaxSessions {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "import exceeds maximum of "+strconv.Itoa(sessions.ImportMaxSessions)+
			" sessions")
	}
	items, problems := sessions.ValidateImport(command.Sessions)
	switch {
	case len(problems) > 0:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "entry "+strconv.Itoa(problems[0].Index)+": "+problems[0].Error)
	case len(items) == 0:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "import contains no sessions")
	}
	transcripts := make([]*sessionsv1.Transcript, len(items))
	for i, item := range items {
		transcripts[i] = export.TranscriptOf(item)
	}
	if transcripts[0].GetSession().GetId() != session {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "first imported session does not match target session")
	}
	var imported []*sessionsv1.Transcript
	importedIDs, skippedIDs := []string{}, []string{}
	for _, t := range transcripts {
		id := t.GetSession().GetId()
		retired, err := retiredIn(ctx, tx, id)
		if err != nil {
			return applied{}, err
		}
		if retired {
			return applied{}, fault.Refuse(fault.ReasonAdmissionConflict, "sessions", "session "+id+" was previously deleted and cannot be restored")
		}
		stored, err := sessionStored(ctx, tx, id)
		if err != nil {
			return applied{}, err
		}
		if stored {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		if t.GetSession().GetProfile() == "" {
			if control == nil || control.Actor.Profile == "" {
				return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "session "+id+" specifies no target profile")
			}
			t.Session.Profile = control.Actor.Profile
		}
		if err := s.importSession(ctx, tx, t, filed[id]); err != nil {
			return applied{}, err
		}
		imported = append(imported, t)
		importedIDs = append(importedIDs, id)
	}
	if control != nil {
		var bound []string
		for _, id := range control.Sessions {
			if slices.Contains(importedIDs, id) && !slices.Contains(bound, id) {
				bound = append(bound, id)
			}
		}
		if err := importHistoryControl(ctx, tx, control.Actor, bound); err != nil {
			return applied{}, err
		}
	}
	// Keep external parent links only when controlled by the importer so deleting an import never cascades externally.
	detached := 0
	for _, t := range imported {
		parent := strings.TrimSpace(t.GetSession().GetParentId())
		if parent == "" || slices.Contains(importedIDs, parent) {
			continue
		}
		held, err := storedBinding(ctx, tx, parent)
		if err != nil {
			return applied{}, err
		}
		own, err := storedBinding(ctx, tx, t.GetSession().GetId())
		if err != nil {
			return applied{}, err
		}
		if held == nil || !authority.BindingsAgree(held, own, rule) {
			t.Session.ParentId = ""
			detached++
		}
	}
	unlinked, err := attachParents(ctx, tx, sessions.ParentsFirst(imported))
	if err != nil {
		return applied{}, err
	}
	detached += unlinked
	for _, t := range imported {
		if err := s.importTitle(ctx, tx, t); err != nil {
			return applied{}, err
		}
	}
	for _, t := range imported {
		if t.GetSession().GetEndReason() != sessions.EndCompression {
			continue
		}
		if _, err := s.reopenOrphan(ctx, tx, t.GetSession().GetId(), ""); err != nil {
			return applied{}, err
		}
	}
	return applied{revised: slices.Clone(importedIDs), touched: slices.Clone(importedIDs), fields: map[string]any{"ok": true,
		"imported": int64(len(importedIDs)), "skipped": int64(len(skippedIDs)), "imported_ids": listOf(importedIDs), "skipped_ids": listOf(skippedIDs),
		"detached": int64(detached), "errors": []any{}}}, nil
}
