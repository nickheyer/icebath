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

// The receipted session mutation: one command of authority.Command and its exact retry receipt in one write, the prepare phase of a
// commit that the process running the session makes, and the bodies of the delete, rewind, import and metadata commands. The policy
// commands, compress, branch and reset run their bodies in picks.go and publish.go. Each body runs inside the write of its mutation and
// returns plain refusals from package fault, and Mutate and PrepareMutation return typed(err, session)

// change is a mutation whose request passed the checks that need no store: the command read back from the canonical JSON of its payload,
// so the write never reads what the caller changes after the call, the receipt key and digest, and for an import the project that each
// session id stays filed under, read before the write
type change struct {
	authority.Mutation
	command     authority.Command
	key, digest string
	filed       map[string]any
}

// mutationRow is the session a mutation names, as the checks of the write read it. found is false for a missing session, whose counters
// read as zero
type mutationRow struct {
	found      bool
	revision   authority.Revision
	generation authority.Generation
	archived   bool
}

// prepareChange runs the checks of the request that need no store, in the order of MutationRequest.Check, reads the command back from
// the canonical JSON of its payload and takes the receipt key and digest. The projects an import files its sessions under are read here,
// before the write, for an import within sessions.ImportMaxSessions, since an import past it is refused in the write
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
		return change{}, fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload does not read back from its JSON form")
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

// importFiled returns, for an import within sessions.ImportMaxSessions, the project each session id of the payload stays filed under:
// the project_id an entry names when this computer keeps that project and has not archived it, and the empty text for an entry whose
// project_id is the empty text, a session the user took out of every project. Every other command reads none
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
			// An explicit detach stays one, as upstream keeps the empty project id
			filed[id] = ""
		case trimmed != "" && s.registry.Filed(trimmed):
			filed[id] = trimmed
		}
	}
	return filed
}

// rewrites reports whether the command writes or removes transcripts, whose write waits for the lock as long as a transcript write does
func (c change) rewrites() bool {
	switch c.command.Operation() {
	case authority.OperationCompress, authority.OperationBranch, authority.OperationReset, authority.OperationRewind,
		authority.OperationImport, authority.OperationDelete:
		return true
	}
	return false
}

// writeChange runs fn in one write, which waits for the lock as long as a transcript write when the command rewrites transcripts
func (s *store) writeChange(ctx context.Context, c change, fn func(tx *sql.Tx) error) error {
	if c.rewrites() {
		return s.writeWithin(ctx, transcriptPatience, fn)
	}
	return s.write(ctx, fn)
}

// readMutationRow reads the counters and the archived flag of the session, and found false for a missing session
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

// mutationChecks runs the checks a mutation and its prepare phase share inside the write, in this order: the epoch; the receipt, where an
// exact retry returns its stored result, also with a stale revision or a refusing guard, and the identity of a receipt with another digest
// refuses admission_conflict; the session, not_found when it is missing, except for an import; the revision, revision_conflict, with a
// missing session at revision zero; the generation when one is sent, stale_generation, also for a missing session; for a delete with a
// guard, the walk of its targets under owner, which refuses ahead of the guard; and the guard. It returns the row of the session, or the
// stored result of an exact retry. Each command body runs the owner check of every session it writes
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
		return mutationRow{}, nil, fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
	case row.revision != c.Revision:
		return mutationRow{}, nil, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "the session changed after its revision was read")
	case c.Generation != nil && (!row.found || row.generation != *c.Generation):
		return mutationRow{}, nil, fault.Refuse(fault.ReasonStaleGeneration, "expected_generation", "a turn started after the generation was read")
	}
	if c.Guard != nil {
		// The walk of a delete refuses a lineage that does not validate ahead of the verdict of the process that runs the session
		if operation == authority.OperationDelete {
			if _, err := deleteTargets(ctx, tx, c.Session, owner); err != nil {
				return mutationRow{}, nil, err
			}
		}
		return mutationRow{}, nil, c.Guard.Refusal()
	}
	return row, nil, nil
}

// PrepareMutation runs the checks of Mutate up to and including the guard in one write, and then reads the local snapshot that the
// process running the session prepares a commit from: runtime_coordination_required for a session without a local receipt, and work on
// the session or on its target refuses session_busy or unknown_execution. A branch also needs both sessions idle, so queued input refuses
// session_busy. An exact retry answers its receipt as a Mutated with Replayed set in place of the snapshot. When the error is nil, exactly
// one of the two results is set.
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
		// The idle rule of the branch commit itself, queued input too, before the process running the session starts any server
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

// Mutate commits one command and its receipt in one write. Before the write it runs MutationRequest.Check. In the write, in this order:
// the epoch; the receipt, where an exact retry answers its stored result with Replayed set and no Gone; the session, not_found when it is
// missing, except for an import; the revision; the generation when one is sent; for a delete with a guard, the walk of its targets; the
// guard; the history write, where a claim of a session that holds no history to claim refuses permission_denied; the command with its
// own checks, each of which runs the owner check of the sessions it writes; then the revision of every session the command changed moves
// forward by one, and the receipt is stored. A failure at any step writes nothing. The result holds session_id, revision and
// execution_generation, read from the session after the command, or the expected revision plus one and the expected generation once a
// delete removed it, operation, and the fields the command answers with. Once the write commits, the watchers hear of the sessions the
// command wrote, and the session hooks of a delete or of a first archive run for each profile.
func (s *store) Mutate(ctx context.Context, epoch authority.Epoch, mutation authority.Mutation) (authority.Mutated, error) {
	c, err := s.prepareChange(mutation)
	if err != nil {
		return authority.Mutated{}, typed(err, mutation.Session)
	}
	var out authority.Mutated
	var done applied
	// removed is set for a delete: the sessions it left without a parent and the removed sessions by profile. archived has the sessions of
	// a first archive by profile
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

// archives reports whether the command archives what it names: an archive with Archived set, or a sidebar command that sets archived
func archives(command authority.Command) bool {
	switch c := command.(type) {
	case authority.Archive:
		return c.Archived
	case authority.Sidebar:
		return c.Archived != nil && *c.Archived
	}
	return false
}

// historyWrite runs the history write of the change after the guard and before the command. A claim binds the history of the session to
// the actor under the owner rule of the change, and a session that holds no history to claim refuses permission_denied. An import control
// is returned for the import body, which binds the sessions it creates once their rows exist, because a binding names the row of its
// session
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
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "the session holds no history to claim")
	}
	return nil, nil
}

// mutationResult returns the result of a committed command: session_id, the revision and the execution generation of the session after
// the command, or the expected revision plus one and the expected generation, null when none was sent, for a session the command
// removed, operation, and then the fields the command answers with, which win over those four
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
	result := map[string]any{"session_id": c.Session, "revision": revision, "execution_generation": generation, "operation": c.command.Operation()}
	maps.Copy(result, fields)
	return result, nil
}

// removal is what a delete removed, read in its write for the watchers and the session hooks after the commit: the targets, the session
// first and the rest sorted, the sessions made from a target that the delete left without a parent, and the targets by profile
type removal struct {
	targets, orphans []string
	byProfile        map[string][]string
}

// applyAction runs the command of the change inside its write. The policy commands, compress, branch and reset run their bodies with the
// prepared commit of the change; a delete removes its targets under the media root of the change, else the retained one of their profile,
// and the owner rule of the change, keeping pinned sessions when it asks to, and returns what it removed; a rewind, an import and the metadata commands run their bodies below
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
	return applied{}, nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "no session change has this name")
}

// applyDelete removes the session and what a delete of it reaches, inside the write of its mutation. What the hooks and the watchers read
// of the rows is read first on the same walk, since the delete body takes the rows: the sessions left without a parent and the targets by
// profile. The delete body then walks the targets again under the owner rule, refuses session_pinned for a pinned target when the command
// keeps pinned sessions, refuses live work, retires the targets with the hosted documents of their inputs under the media root, and
// removes the rows. The media root is the one the mutation carries, else the retained media root of the profile the session is on, and
// a target on another profile also records the hosted documents of its inputs under the retained media root of its own profile, read
// before the delete body takes its inputs. The result names the deleted ids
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

// deleteRoot returns the media root that a delete of the session records the hosted documents of the inputs of its targets under: the
// root given, else the retained media root of the profile the session is on. byProfile has the targets by the profile each one is on.
// The delete body records the inputs of a target on another profile under the retained media root of that profile itself
func (s *store) deleteRoot(session, given string, byProfile map[string][]string) string {
	if given != "" {
		return given
	}
	return s.rootOf(byProfile, session)
}

// applyMetadata writes a rename, an archive or a sidebar command inside the write of its mutation, one payload key at a time in sorted key
// order, over the conversation of the session, every session of which must pass the owner check first:
//
//   - title goes on the live tip of the compression chain of the session through the title rules of a user title, which refuse the name
//     of a hidden Bot Session and a title another session holds where a rename can't take it. Every session it wrote, a session it freed
//     the title from included, changes, and when it wrote one, every session of the conversation changes too. A title that is empty once
//     cleaned clears the title of every session of the conversation through the same rules, so a hidden Bot Session refuses the clear.
//     The result holds the title of the tip after the write
//   - project_membership files every session of the conversation under the project it names, under none for a detached membership and
//     under the project of its folder for an automatic one, and the result holds the membership and the project_id stored
//   - archived, hidden and pinned set the flag on every session of the conversation, an archive also clearing the mark of the idle sweep,
//     and an archive retires the Bot Session title, as a deliberate archive does. unread sets the read watermark of every session to zero,
//     before every activity, and a false unread marks them read now. Pinning leaves the hidden flag as it is
//
// It returns every session that changed, whose revision the commit moves forward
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
			// A deliberate archive retires the Bot Session title, so the conversation is an ordinary archived one and the bot makes a fresh
			// Bot Session at its next message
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

// renameOn sets the title of a rename on the tip of the compression chain of the session and returns the title the tip holds after the
// write, nil for none. Every session it wrote goes to add, and with any written, every session of scope, the conversation of the session.
// A title that is empty once cleaned then clears every session of scope through the same rules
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
		// An untitled tip lists under the title of an earlier session of its chain, so a clear clears the whole conversation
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

// userTitle writes the title on the session as a user title and returns the sessions it wrote: the session, after the session it freed
// the title from when another session held it. A missing session writes none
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

// rewindInTransaction takes back the transcript of a local conversation from the target user message, inside the write of its mutation.
// The transcript is the target of the receipt of the conversation whose creation id is the session, validated, or the session itself
// when it holds no receipt. Both sessions must be idle. The target must be an active user message of the transcript, else invalid_params
// for target_message_id, with the detail authority.CompactedTargetDetail when a compression summarized it; then a transcript that
// compression closed refuses, naming the tip that takes its writes. The target and every active message after it are taken back; a
// summary carrier keeps its handoff as a new hidden message the model reads, and a command that asks to keep the handoff of a target that
// is no summary carrier with a turn the user sent refuses invalid_params.
// The runtime generation of the session moves forward. The result counts the messages taken back and holds the target message with the
// prompt the user typed, as the protojson object of the message, the newest active message left and the message that keeps the handoff,
// each null when there is none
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
	// The write guards of the transcript run after the target checks, as upstream's rewind_in_transaction runs them: a live summary lock,
	// a live turn lease and last a transcript that compression closed, naming the tip that takes its writes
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

// typedTarget returns the target message of a rewind as its receipt holds it: the protojson object of the stored message with the proto
// field names, whose text is the prompt the user typed, the ask of a summary carrier without its handoff and the typed prompt of a
// message whose model text stands in for it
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
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "target_message", "the target message does not read as a JSON object")
	}
	return object, nil
}

// summarizedByCompaction reports whether the message is a user message that a compression took out of the live transcript of physical,
// as against one a rewind took back, a message of another role or no message at all. A summary in place folds a message on the
// transcript itself, active 0 and compacted 1, while a rewind leaves compacted 0; a summary that started a continuation leaves the
// message shown on an earlier session of the conversation of physical, active or folded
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

// importInTransaction imports the sessions of an export inside the write of its mutation. The entries are checked as one import payload
// by sessions.ValidateImport, and a payload of more than sessions.ImportMaxSessions entries, an entry the checks refuse, a payload with no
// entry, or a first entry that is not the session the mutation names is invalid_params for sessions. Each session, in payload order: an
// id a delete retired refuses admission_conflict, because a deleted session is not restored beside its fence; an id the store has is
// skipped; any other is stored in the profile its entry names, else the profile of the import control, with the project filed for it.
// The import control then binds the sessions this import stored that it names. A parent outside this import is kept only when its
// history-control binding agrees with the child's under the owner rule, and every other such link is detached; the rest link as an import
// links them, titles land once every link is made, and a session that ended for a compression whose continuation never came opens again.
// The result counts and names the stored and the skipped sessions and counts the detached links
func (s *store) importInTransaction(ctx context.Context, tx *sql.Tx, session string, command authority.Import, control *authority.ImportControl,
	rule *authority.OwnerRule, filed map[string]any) (applied, error) {
	if len(command.Sessions) > sessions.ImportMaxSessions {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "an import holds at most "+strconv.Itoa(sessions.ImportMaxSessions)+
			" sessions")
	}
	items, problems := sessions.ValidateImport(command.Sessions)
	switch {
	case len(problems) > 0:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "entry "+strconv.Itoa(problems[0].Index)+": "+problems[0].Error)
	case len(items) == 0:
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "the import holds no session")
	}
	transcripts := make([]*sessionsv1.Transcript, len(items))
	for i, item := range items {
		transcripts[i] = export.TranscriptOf(item)
	}
	if transcripts[0].GetSession().GetId() != session {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "the first session of the import is not the session the change names")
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
			return applied{}, fault.Refuse(fault.ReasonAdmissionConflict, "sessions", "session "+id+" was deleted here; a deleted session is not restored")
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
				return applied{}, fault.Refuse(fault.ReasonInvalidParams, "sessions", "session "+id+" names no profile to import it into")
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
	// A parent outside this import is kept only when it is history the importer controls already, so an import never grafts itself onto a
	// chain of another owner, which a delete of the import would then remove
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
