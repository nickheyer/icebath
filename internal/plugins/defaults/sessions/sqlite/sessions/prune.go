package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// pruneBatch limits the sessions deleted per write transaction so other writers can interleave.
	// Larger conversations are deleted in their own single transaction.
	pruneBatch = 200
	// emptyAge is the idle duration after which empty sessions are swept.
	emptyAge = 24 * time.Hour
	// nativeInputs is the profile documents subdirectory storing input files by SHA-256 digest.
	nativeInputs = "native-inputs"
	// neverActiveDay is one day in PruneRequest.never_active_days.
	neverActiveDay = 24 * time.Hour
	// cleanUpInstance is the default epoch label used when starting an explicit list cleanup without one.
	cleanUpInstance = "prune"
)

// staleOpenSources lists sources with empty open sessions removed by the empty sweep.
// Terminal, CLI, API server, and editor sessions stay open between turns.
var staleOpenSources = []string{"cron", "kanban", sessions.SourceSubagent, "tool", recoveredSource}

// errOwnedPrune rejects prunes or estimates with filters including active process sessions.
var errOwnedPrune = errors.New("Cannot delete sessions running in an active terminal or server. Archive them instead.")

// unpinnedSQL returns a SQL predicate requiring that no session in the aliased row's conversation is pinned.
func unpinnedSQL(alias string) string {
	return `NOT EXISTS (SELECT 1 FROM sessions p WHERE p.pinned = 1 AND p.conversation_id = ` + alias + `.conversation_id AND (` + alias +
		`.conversation_id <> '' OR p.id = ` + alias + `.id))`
}

// mediaRoot returns the profile's retained media root directory (hosted input documents stored by byte digest),
// resolved with symlinks for document-hosting checks.
func (s *store) mediaRoot(profile string) string {
	return fsx.Resolved(filepath.Join(s.config.ProfileDir(profile), filepath.FromSlash(mediacache.Documents), nativeInputs))
}

// selection builds SQL WHERE conditions and arguments (over alias s) selecting the newest session in each matching
// conversation for pruning or archiving, gating owned, archived, and pinned sessions by filter flags.
func (s *store) selection(f *sessionsv1.Filter, keys []string) ([]string, []any) {
	// Use lastActive(s) so recency bounds reflect either recorded activity or newest message timestamp.
	bounded := cloneFilter(f)
	bounded.ActiveBefore, bounded.ActiveAfter = nil, nil
	where, args := s.where(bounded, true)
	if t := f.GetActiveBefore(); t != nil {
		where, args = append(where, lastActive("s")+" < ?"), append(args, seconds(t.AsTime()))
	}
	if t := f.GetActiveAfter(); t != nil {
		where, args = append(where, lastActive("s")+" >= ?"), append(args, seconds(t.AsTime()))
	}
	where = append(where, "NOT "+continuedSQL("s"))
	// Spend ledgers are the sole record of background work cost, so pruning skips them unless
	// explicitly selected by ID or ledger end reason.
	if len(f.GetIds()) == 0 && !sessions.IsLedger(f.GetEndReason()) {
		where = append(where, "COALESCE(s.end_reason, '') NOT IN (?, ?)")
		args = append(args, sessions.LedgerCurator, sessions.LedgerReview)
	}
	if !f.GetIncludeOwned() && len(keys) > 0 {
		where = append(where, "s.owner NOT IN ("+marks(len(keys))+")")
		args = append(args, strings2any(keys)...)
		if other := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k == s.self() }); len(other) > 0 {
			where = append(where, "s.created_by NOT IN ("+marks(len(other))+")")
			args = append(args, strings2any(other)...)
		}
	}
	if !f.GetIncludeArchived() {
		where = append(where, "s.archived = 0")
	}
	if !f.GetIncludePinned() {
		where = append(where, unpinnedSQL("s"))
	}
	return where, args
}

// candidates returns matching sessions ordered by least recently active, then earliest started.
func (s *store) candidates(ctx context.Context, q querier, where []string, args []any) ([]*sessionsv1.Session, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+columns+` FROM sessions s`+whereSQL(where)+` ORDER BY `+lastActive("s")+`, s.started_at, s.id`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Session
	for rows.Next() {
		session, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(out...)
	return out, nil
}

// spared counts matching sessions excluded by active ownership and pinned conversations, narrowed by extra predicates.
func (s *store) spared(ctx context.Context, q querier, f *sessionsv1.Filter, keys []string, more ...string) (int32, int32, error) {
	count := func(change func(f *sessionsv1.Filter)) (int32, error) {
		copied := cloneFilter(f)
		change(copied)
		where, args := s.selection(copied, keys)
		var n int32
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s`+whereSQL(append(where, more...)), args...).Scan(&n)
		return n, err
	}
	total, err := count(func(*sessionsv1.Filter) {})
	if err != nil {
		return 0, 0, err
	}
	var owned, pinned int32
	if !f.GetIncludeOwned() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludeOwned = true })
		if err != nil {
			return 0, 0, err
		}
		owned = all - total
	}
	if !f.GetIncludePinned() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludePinned = true })
		if err != nil {
			return 0, 0, err
		}
		pinned = all - total
	}
	return owned, pinned, nil
}

func cloneFilter(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f == nil {
		return &sessionsv1.Filter{}
	}
	return proto.Clone(f).(*sessionsv1.Filter)
}

// selected returns sessions matching f plus spared owned and pinned counts, narrowed by extra predicates.
func (s *store) selected(ctx context.Context, f *sessionsv1.Filter, keys []string, more ...string) ([]*sessionsv1.Session, int32, int32,
	error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	defer done()
	owned, pinned, err := s.spared(ctx, db, f, keys, more...)
	if err != nil {
		return nil, 0, 0, err
	}
	where, args := s.selection(f, keys)
	list, err := s.candidates(ctx, db, append(where, more...), args)
	return list, owned, pinned, err
}

// Prune lists and deletes conversations matching the filter (or simulates deletion on dry run).
// With never_active_days set it prunes never-active chat sessions instead. With explicit IDs it deletes via runtime
// mutations, or sweeps in pruneBatch transactions, skipping locked conversations and pruning expired tombstones.
func (s *store) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	return s.PruneGuarded(ctx, request, nil)
}

// PruneGuarded prunes like Prune, dropping every candidate allow refuses before any write, keeping sweep retention and never-active checks.
func (s *store) PruneGuarded(ctx context.Context, request *sessionsv1.PruneRequest, allow func(string) bool) (*sessionsv1.PruneResponse, error) {
	if request.NeverActiveDays != nil {
		return s.pruneNeverActive(ctx, request, allow)
	}
	f := cloneFilter(request.GetFilter())
	if f.GetIncludeOwned() {
		return nil, errOwnedPrune
	}
	keys := s.living()
	out := &sessionsv1.PruneResponse{}
	var err error
	if out.Sessions, out.Owned, out.Pinned, err = s.selected(ctx, f, keys); err != nil {
		return nil, err
	}
	if request.GetDryRun() {
		return out, nil
	}
	if allow != nil {
		out.Sessions = slices.DeleteFunc(out.Sessions, func(row *sessionsv1.Session) bool { return !allow(row.GetId()) })
	}
	if len(f.GetIds()) > 0 {
		return s.cleanUp(ctx, f, out)
	}
	return s.sweep(ctx, f, keys, out)
}

// swept records one sweep batch's deleted IDs (grouped by profile), deleted tip IDs, and skipped tip IDs.
type swept struct {
	removed, tips, skipped []string
	byProfile              map[string][]string
}

// sweep deletes the target conversations in batches, records skipped sessions, and prunes expired tombstones.
func (s *store) sweep(ctx context.Context, f *sessionsv1.Filter, keys []string, out *sessionsv1.PruneResponse) (*sessionsv1.PruneResponse,
	error) {
	listed := out.GetSessions()
	out.Sessions = nil
	byID := map[string]*sessionsv1.Session{}
	// Mapping each conversation member ID to its newest listed session ID before writing.
	conversations := map[string]string{}
	var members []string
	if len(listed) > 0 {
		db, done, err := s.read(ctx)
		if err != nil {
			return nil, err
		}
		for _, session := range listed {
			byID[session.GetId()] = session
			chain, err := lineage(ctx, db, session.GetId())
			if err != nil {
				done()
				return nil, err
			}
			for _, id := range chain {
				if _, seen := conversations[id]; !seen {
					conversations[id] = session.GetId()
					members = append(members, id)
				}
			}
		}
		done()
	}
	var removed, skipped []string
	byProfile := map[string][]string{}
	var failure error
	for _, batch := range batches(members, conversations) {
		var tips []string
		for _, id := range batch {
			if tip := conversations[id]; !slices.Contains(tips, tip) {
				tips = append(tips, tip)
			}
		}
		got, err := s.sweepBatch(ctx, f, keys, tips)
		if err != nil {
			if len(removed) > 0 && errors.Is(err, fault.ErrContention) {
				log.Warn().Int("deleted", len(removed)).Msg("The session prune stopped early because another writer busy-locked the session database. " +
					"Its next run deletes the rest")
				out.StoppedEarly = true
				break
			}
			failure = err
			break
		}
		removed = append(removed, got.removed...)
		skipped = append(skipped, got.skipped...)
		gather(byProfile, got.byProfile)
		for _, tip := range got.tips {
			out.Sessions = append(out.Sessions, byID[tip])
		}
	}
	if failure == nil {
		// Prune expired tombstones even when no sessions were deleted.
		if err := s.write(ctx, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) }); err != nil {
			if len(removed) == 0 || !errors.Is(err, fault.ErrContention) {
				failure = err
			} else {
				log.Warn().Int("deleted", len(removed)).Msg("Deferred session tombstone cleanup to next prune because another writer busy-locked the database")
			}
		}
	}
	if len(removed) > 0 {
		s.changed(removed...)
		s.deleted(ctx, byProfile, "prune", "")
	}
	out.Deleted = int32(len(removed))
	out.DeletedIds = removed
	slices.Sort(skipped)
	out.Skipped = slices.Compact(skipped)
	if failure != nil {
		if len(removed) == 0 {
			return nil, failure
		}
		return out, failure
	}
	return out, nil
}

// sweepBatch deletes matching conversations atomically in one transaction, skipping locked conversations.
func (s *store) sweepBatch(ctx context.Context, f *sessionsv1.Filter, keys, tips []string) (swept, error) {
	var out swept
	err := s.write(ctx, func(tx *sql.Tx) error {
		out = swept{}
		where, args := s.selection(f, keys)
		where = append(where, "s.id IN ("+marks(len(tips))+")")
		rows, err := tx.QueryContext(ctx, `SELECT s.id FROM sessions s`+whereSQL(where), append(args, strings2any(tips)...)...)
		if err != nil {
			return err
		}
		matching, err := collect(rows)
		if err != nil {
			return err
		}
		// Mapping each session ID in this batch to its conversation tip ID.
		conversation := map[string]string{}
		var candidates, kept []string
		for _, tip := range tips {
			if !slices.Contains(matching, tip) {
				continue
			}
			chain, err := lineage(ctx, tx, tip)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(chain, func(id string) bool { _, taken := conversation[id]; return taken }) {
				continue
			}
			held, err := s.held(ctx, tx, chain)
			if err != nil {
				return err
			}
			if held {
				out.skipped = append(out.skipped, tip)
				continue
			}
			for _, id := range chain {
				conversation[id] = tip
			}
			candidates = append(candidates, chain...)
			kept = append(kept, tip)
		}
		fenced, err := s.retireSwept(ctx, tx, candidates, wholeConversations(conversation))
		if err != nil {
			return err
		}
		for _, tip := range kept {
			if slices.Contains(fenced, tip) {
				out.tips = append(out.tips, tip)
			} else {
				out.skipped = append(out.skipped, tip)
			}
		}
		if out.byProfile, err = profilesOf(ctx, tx, fenced); err != nil {
			return err
		}
		if err := deleteRows(ctx, tx, fenced); err != nil {
			return err
		}
		out.removed = fenced
		return nil
	})
	return out, err
}

// held reports whether any session in chain is locked by a live owner, turn lease, or summary lock, releasing stale owner claims.
func (s *store) held(ctx context.Context, tx *sql.Tx, chain []string) (bool, error) {
	for _, id := range chain {
		err := s.check(ctx, tx, id, false)
		if err == nil {
			err = s.requireUnleased(ctx, tx, id)
		}
		if err == nil {
			continue
		}
		if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere || fault.GuardRefusal(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// retireSwept fences prunable sessions via retirePrunable and records retained media under each session's profile media root.
func (s *store) retireSwept(ctx context.Context, tx *sql.Tx, ids []string, keep func([]string) ([]string, error)) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	byProfile, err := profilesOf(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	profile := map[string]string{}
	for name, members := range byProfile {
		for _, id := range members {
			profile[id] = name
		}
	}
	first := profile[ids[0]]
	elsewhere := map[string][]*jsonx.Object{}
	for _, id := range ids {
		if name, ok := profile[id]; ok && name != first {
			if elsewhere[id], err = storedMedia(ctx, tx, id, s.mediaRoot(name)); err != nil {
				return nil, err
			}
		}
	}
	fenced, err := retirePrunable(ctx, tx, ids, s.mediaRoot(first), keep)
	if err != nil {
		return nil, err
	}
	for _, id := range fenced {
		if err := retireMedia(ctx, tx, elsewhere[id]); err != nil {
			return nil, err
		}
	}
	return fenced, nil
}

// storedMedia reads retained media references from the session's admission ledger rows before deletion.
func storedMedia(ctx context.Context, q querier, session, root string) ([]*jsonx.Object, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? ORDER BY seq`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []*jsonx.Object
	for rows.Next() {
		row, err := scanLedger(rows.Scan)
		if err != nil {
			return nil, err
		}
		refs = append(refs, inputMedia(row.Payload, row.Request, root)...)
	}
	return refs, rows.Err()
}

// wholeConversations returns a retention filter retaining sessions unless every segment in their conversation is eligible for deletion.
func wholeConversations(conversation map[string]string) func([]string) ([]string, error) {
	return func(ids []string) ([]string, error) {
		members, given := map[string]int{}, map[string]int{}
		for _, key := range conversation {
			members[key]++
		}
		for _, id := range ids {
			given[conversation[id]]++
		}
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return given[conversation[id]] < members[conversation[id]] }), nil
	}
}

// keepContinued returns a retention filter for ghost sweeps that retains sessions still referenced by an active continuation outside ids.
func keepContinued(ctx context.Context, q querier) func([]string) ([]string, error) {
	return func(ids []string) ([]string, error) {
		given := map[string]bool{}
		for _, id := range ids {
			given[id] = true
		}
		var out []string
		for _, id := range ids {
			rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE parent_session_id = ? AND relation = ?`, id,
				sessions.RelationContinuation)
			if err != nil {
				return nil, err
			}
			children, err := collect(rows)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(children, func(child string) bool { return !given[child] }) {
				out = append(out, id)
			}
		}
		return out, nil
	}
}

// batches groups IDs into pruneBatch-sized write batches without splitting a conversation across batches.
func batches(ids []string, conversations map[string]string) [][]string {
	var order []string
	members := map[string][]string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		key := cmp.Or(conversations[id], id)
		if _, known := members[key]; !known {
			order = append(order, key)
		}
		members[key] = append(members[key], id)
	}
	var out [][]string
	var current []string
	for _, key := range order {
		group := members[key]
		if len(current) > 0 && len(current)+len(group) > pruneBatch {
			out = append(out, current)
			current = nil
		}
		current = append(current, group...)
	}
	if len(current) > 0 {
		out = append(out, current)
	}
	return out
}

// cleanUp deletes explicit listed sessions via runtime mutations, tracking pinned and skipped counts and pruning expired tombstones.
func (s *store) cleanUp(ctx context.Context, f *sessionsv1.Filter, out *sessionsv1.PruneResponse) (*sessionsv1.PruneResponse, error) {
	listed := out.GetSessions()
	out.Sessions = nil
	var epoch authority.Epoch
	if len(listed) > 0 {
		var err error
		if epoch, err = s.cleanUpEpoch(ctx); err != nil {
			return nil, err
		}
	}
	// Allow deleting pinned conversations only when IncludePinned is requested.
	command := authority.Delete{KeepPinned: new(true)}
	if f.GetIncludePinned() {
		command = authority.Delete{}
	}
	var skipped []string
	finish := func(err error) (*sessionsv1.PruneResponse, error) {
		slices.Sort(skipped)
		out.Skipped = skipped
		if err != nil && len(out.GetSessions()) == 0 {
			return nil, err
		}
		return out, err
	}
	for _, session := range listed {
		id := session.GetId()
		revision, generation, found, err := s.counters(ctx, id)
		if err != nil {
			return finish(err)
		}
		if !found {
			continue
		}
		mutated, err := s.Runtime().Mutate(ctx, epoch, authority.Mutation{MutationRequest: authority.MutationRequest{
			Principal: authority.PrincipalLocal.With(s.self()), Session: id, Request: authority.RequestID(""), Revision: revision,
			Generation: &generation, Command: command}, MediaRoot: s.mediaRoot(session.GetProfile())})
		refusal, refused := fault.Refused(err)
		switch {
		case err == nil:
		case refused && refusal.Reason == fault.ReasonSessionPinned:
			out.Pinned++
			continue
		case errors.Is(err, sessions.ErrNotFound) || refused && refusal.Reason == fault.ReasonNotFound:
			continue
		case cleanUpHeld(err, refusal):
			skipped = append(skipped, id)
			continue
		default:
			return finish(err)
		}
		out.Sessions = append(out.Sessions, session)
		if mutated.Gone != nil {
			out.Deleted += int32(len(mutated.Gone.Sessions))
			out.DeletedIds = append(out.DeletedIds, mutated.Gone.Sessions...)
		}
	}
	// Prune expired tombstones even when no sessions were deleted.
	if err := s.write(ctx, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) }); err != nil {
		if out.GetDeleted() == 0 || !errors.Is(err, fault.ErrContention) {
			return finish(err)
		}
		log.Warn().Int32("deleted", out.GetDeleted()).Msg("Deferred tombstone cleanup to next prune because another writer busy-locked the database")
	}
	return finish(nil)
}

// cleanUpHeld reports whether a runtime delete failed because the session is locked or stale.
func cleanUpHeld(err error, refusal *fault.Refusal) bool {
	if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere || fault.GuardRefusal(err) || errors.Is(err, fault.ErrStale) {
		return true
	}
	if refusal == nil {
		return false
	}
	switch refusal.Reason {
	case fault.ReasonSessionBusy, fault.ReasonUnknownExecution, fault.ReasonRevisionConflict, fault.ReasonStaleGeneration:
		return true
	}
	return false
}

// cleanUpEpoch returns this store's active runtime epoch, starting one if absent.
func (s *store) cleanUpEpoch(ctx context.Context) (authority.Epoch, error) {
	epochs := s.Epochs()
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, cleanUpInstance)
}

// counters reads the session's runtime revision and generation, returning false if missing.
func (s *store) counters(ctx context.Context, id string) (authority.Revision, authority.Generation, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	defer done()
	var revision, generation int64
	switch err := db.QueryRowContext(ctx, `SELECT runtime_revision, runtime_generation FROM sessions WHERE id = ?`, id).Scan(&revision,
		&generation); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, 0, false, nil
	case err != nil:
		return 0, 0, false, err
	}
	return authority.Revision(revision), authority.Generation(generation), true, nil
}

// emptyRule defines a SQL predicate and arguments matching empty sessions eligible for sweeping.
type emptyRule struct {
	where   string
	args    []any
	chained bool
}

// ghostRule matches ended, untitled, messageless sessions of a client app older than emptyAge: the ones a window opened and nobody
// ever wrote in.
func ghostRule(profile string) emptyRule {
	clients := surfaces.Interactive()
	held := make([]any, len(clients))
	for i, client := range clients {
		held[i] = client
	}
	return emptyRule{where: surfaceOf("s") + ` IN (` + marks(len(clients)) + `) AND COALESCE(s.title, '') = '' AND s.ended_at IS NOT NULL AND s.started_at < ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`,
		args: append(held, now()-emptyAge.Seconds(), profile, profile), chained: true}
}

// staleOpenRule matches unpinned, untitled, messageless open sessions from staleOpenSources inactive past emptyAge.
func staleOpenRule(profile string) emptyRule {
	cutoff := now() - emptyAge.Seconds()
	listed := marks(len(staleOpenSources))
	args := append(strings2any(staleOpenSources), strings2any(staleOpenSources)...)
	return emptyRule{where: `s.ended_at IS NULL AND ` + unpinnedSQL("s") + ` AND COALESCE(s.title, '') = '' AND (s.source IN (` + listed +
		`) OR ` + surfaceOf("s") + ` IN (` + listed + `)) AND s.started_at < ? AND ` + lastActive("s") + ` < ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`,
		args: append(args, cutoff, cutoff, profile, profile)}
}

// emptySwept records ghost and stale-open IDs removed or matched, plus early contention stop state.
type emptySwept struct {
	Ghosts, StaleOpen []string
	StoppedEarly      bool
}

// SweepEmpty removes old empty sessions (ended untitled sessions of client apps and stale open background
// sessions older than one day), or lists them in dry-run mode. Partial write failures report prior removals.
func (s *store) SweepEmpty(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	found, err := s.Sweep(ctx, &sessionsv1.SweepRequest{Profile: r.GetProfile(), DryRun: r.GetDryRun()})
	if found == nil {
		return err
	}
	ghosts, open := len(found.GetGhosts()), len(found.GetStaleOpen())
	if err == nil && ghosts+open == 0 {
		return &sessions.Unneeded{Text: "No empty sessions are old enough to remove."}
	}
	what := fmt.Sprintf("%s of client apps that ended with no messages and %s left open with no messages from schedules, boards, subagents, "+
		"tools, or rescues", strs.Count(ghosts, "session"), strs.Count(open, "session"))
	if r.GetDryRun() {
		progress("Dry run: would remove "+what+". Run it again without a dry run to delete them.", sessions.ToneGood)
		return nil
	}
	if err != nil {
		progress("Removed "+what+" before the sweep failed.", sessions.ToneWarn)
		return err
	}
	if found.GetStoppedEarly() {
		progress("Removed "+what+", then stopped because another writer busy-locked the database. Run again for the remaining sessions.",
			sessions.ToneWarn)
		return nil
	}
	progress("Removed "+what+".", sessions.ToneGood)
	return nil
}

// Estimate returns prunable session and message byte counts against store totals without deleting data.
// When whole is false, only conversation tip sessions are counted, and when whole is true, all cascaded deletions are included.
func (s *store) Estimate(ctx context.Context, request *sessionsv1.PruneRequest, whole bool) (*sessionsv1.PruneEstimate, error) {
	f := cloneFilter(request.GetFilter())
	neverActive := request.NeverActiveDays != nil
	// Selected IDs when gathered explicitly instead of via a SQL query.
	var ids []string
	if neverActive {
		profile, age, err := neverActiveAge(request)
		if err != nil {
			return nil, err
		}
		found, err := routing{s}.NeverActive(ctx, profile, age)
		if err != nil {
			return nil, err
		}
		ids, err = routing{s}.loneCandidates(ctx, found)
		if err != nil {
			return nil, err
		}
	} else if f.GetIncludeOwned() {
		return nil, errOwnedPrune
	}
	listed := neverActive || len(f.GetIds()) > 0
	var keys []string
	if !neverActive {
		keys = s.living()
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var taken string
	var args []any
	if !neverActive {
		where, values := s.selection(f, keys)
		taken, args = `SELECT s.id FROM sessions s`+whereSQL(where), values
		switch {
		case listed:
			rows, err := db.QueryContext(ctx, taken, args...)
			if err != nil {
				return nil, err
			}
			if ids, err = collect(rows); err != nil {
				return nil, err
			}
		case whole:
			taken = `SELECT w.id FROM sessions w WHERE w.conversation_id IN (SELECT s.conversation_id FROM sessions s` + whereSQL(where) + `)`
		}
	}
	if listed {
		if whole {
			if ids, err = deleteReach(ctx, db, ids); err != nil {
				return nil, err
			}
		}
		// Marshal as a JSON array because json_each treats NULL as one row.
		list, err := json.Marshal(append([]string{}, ids...))
		if err != nil {
			return nil, err
		}
		taken, args = `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, []any{string(list)}
	}
	out := &sessionsv1.PruneEstimate{}
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM (`+taken+`)), (SELECT COUNT(*) FROM sessions)`, args...).Scan(&out.Prunable,
		&out.Total); err != nil {
		return nil, err
	}
	if out.Prunable == 0 {
		return out, nil
	}
	size, err := messageBytes(ctx, db)
	if err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+size+`), 0) FROM messages m WHERE m.session_id IN (`+taken+`)`, args...).Scan(
		&out.PrunableBytes); err != nil {
		return nil, err
	}
	var total int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+size+`), 0) FROM messages m`).Scan(&total); err != nil {
		return nil, err
	}
	out.TotalBytes = &total
	return out, nil
}

// deleteReach returns all unique session IDs transitively reached by runtime deletion of ids.
func deleteReach(ctx context.Context, q querier, ids []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if seen[id] {
			continue
		}
		targets, err := deleteTargets(ctx, q, id, nil)
		if err != nil {
			return nil, err
		}
		for _, target := range targets {
			if !seen[target] {
				seen[target] = true
				out = append(out, target)
			}
		}
	}
	return out, nil
}

// messageBytes returns a SQL expression summing byte lengths of text/blob/untyped columns on message alias m.
func messageBytes(ctx context.Context, q querier) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') WHERE UPPER(type) IN ('TEXT', 'BLOB', '')`)
	if err != nil {
		return "", err
	}
	names, err := collect(rows)
	if err != nil {
		return "", err
	}
	terms := make([]string, len(names))
	for i, name := range names {
		terms[i] = `COALESCE(LENGTH(CAST(m."` + strings.ReplaceAll(name, `"`, `""`) + `" AS BLOB)), 0)`
	}
	return cmp.Or(strings.Join(terms, " + "), "0"), nil
}

// CountPrune counts prunable conversations and those spared by live ownership or conversation pins.
func (s *store) CountPrune(ctx context.Context, f *sessionsv1.Filter) (*sessionsv1.PruneCounts, error) {
	f = cloneFilter(f)
	keys := s.living()
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	count := func(f *sessionsv1.Filter, extra ...string) (int64, error) {
		where, args := s.selection(f, keys)
		var n int64
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s`+whereSQL(append(where, extra...)), args...).Scan(&n)
		return n, err
	}
	out := &sessionsv1.PruneCounts{}
	if out.Matches, err = count(f); err != nil {
		return nil, err
	}
	if !f.GetIncludeOwned() {
		all := cloneFilter(f)
		all.IncludeOwned = true
		taken, err := count(all)
		if err != nil {
			return nil, err
		}
		out.Open = taken - out.Matches
	}
	pinned := cloneFilter(f)
	pinned.IncludePinned = true
	if out.Pinned, err = count(pinned, "NOT "+unpinnedSQL("s")); err != nil {
		return nil, err
	}
	return out, nil
}

// Sweep removes empty sessions across one or all profiles (or lists them on dry run), returning partial results on error.
func (s *store) Sweep(ctx context.Context, request *sessionsv1.SweepRequest) (*sessionsv1.SweepResponse, error) {
	found, err := s.sweepEmpty(ctx, request.GetProfile(), request.GetDryRun())
	if err != nil && (request.GetDryRun() || len(found.Ghosts)+len(found.StaleOpen) == 0) {
		return nil, err
	}
	return &sessionsv1.SweepResponse{Ghosts: found.Ghosts, StaleOpen: found.StaleOpen, StoppedEarly: found.StoppedEarly}, err
}

// sweepEmpty runs the ghost sweep followed by the stale open session sweep, halting if contention stops early.
func (s *store) sweepEmpty(ctx context.Context, profile string, dryRun bool) (emptySwept, error) {
	var out emptySwept
	var err error
	if out.Ghosts, out.StoppedEarly, err = s.sweepRows(ctx, ghostRule(profile), dryRun); err != nil || out.StoppedEarly {
		return out, err
	}
	out.StaleOpen, out.StoppedEarly, err = s.sweepRows(ctx, staleOpenRule(profile), dryRun)
	return out, err
}

// sweepRows deletes sessions matching rule in pruneBatch transactions, stopping early on write contention and notifying watchers.
func (s *store) sweepRows(ctx context.Context, rule emptyRule, dryRun bool) ([]string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, false, err
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id FROM sessions s WHERE `+rule.where+` ORDER BY s.started_at, s.id`, rule.args...)
	if err != nil {
		done()
		return nil, false, err
	}
	found, err := collect(rows)
	if err != nil {
		done()
		return nil, false, err
	}
	conversations := map[string]string{}
	for _, chunk := range chunks(found) {
		rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id IN (`+marks(len(chunk))+`)`,
			strings2any(chunk)...)
		if err != nil {
			done()
			return nil, false, err
		}
		for rows.Next() {
			var id, conversation string
			if err := rows.Scan(&id, &conversation); err != nil {
				rows.Close()
				done()
				return nil, false, err
			}
			conversations[id] = conversation
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			done()
			return nil, false, err
		}
	}
	if dryRun && rule.chained && len(found) > 0 {
		keep := keepContinued(ctx, db)
		for len(found) > 0 {
			next, err := keep(found)
			if err != nil {
				done()
				return nil, false, err
			}
			if len(next) == len(found) {
				break
			}
			found = next
		}
	}
	done()
	if dryRun || len(found) == 0 {
		return found, false, nil
	}
	var removed []string
	byProfile := map[string][]string{}
	stopped := false
	var failure error
	for _, batch := range batches(found, conversations) {
		var got []string
		var owners map[string][]string
		err := s.write(ctx, func(tx *sql.Tx) error {
			got, owners = nil, nil
			// Split large batches into chunked IN clauses to stay within SQLite variable limits.
			var still []string
			for _, chunk := range chunks(batch) {
				rows, err := tx.QueryContext(ctx, `SELECT s.id FROM sessions s WHERE s.id IN (`+marks(len(chunk))+`) AND `+rule.where,
					append(strings2any(chunk), rule.args...)...)
				if err != nil {
					return err
				}
				matched, err := collect(rows)
				if err != nil {
					return err
				}
				still = append(still, matched...)
			}
			var quiet []string
			for _, id := range still {
				held, err := s.held(ctx, tx, []string{id})
				if err != nil {
					return err
				}
				if !held {
					quiet = append(quiet, id)
				}
			}
			var keep func([]string) ([]string, error)
			if rule.chained {
				keep = keepContinued(ctx, tx)
			}
			fenced, err := s.retireSwept(ctx, tx, quiet, keep)
			if err != nil {
				return err
			}
			if owners, err = profilesOf(ctx, tx, fenced); err != nil {
				return err
			}
			if err := deleteRows(ctx, tx, fenced); err != nil {
				return err
			}
			got = fenced
			return nil
		})
		if err != nil {
			if len(removed) > 0 && errors.Is(err, fault.ErrContention) {
				log.Warn().Int("deleted", len(removed)).Msg("The sweep of empty sessions stopped early because another writer busy-locked the " +
					"session database. Its next run removes the rest")
				stopped = true
				break
			}
			failure = err
			break
		}
		removed = append(removed, got...)
		gather(byProfile, owners)
	}
	if len(removed) > 0 {
		s.changed(removed...)
		s.deleted(ctx, byProfile, "prune", "")
	}
	return removed, stopped, failure
}

// pruneNeverActive deletes or lists standalone never-active chat sessions older than never_active_days.
func (s *store) pruneNeverActive(ctx context.Context, request *sessionsv1.PruneRequest, allow func(string) bool) (*sessionsv1.PruneResponse, error) {
	profile, age, err := neverActiveAge(request)
	if err != nil {
		return nil, err
	}
	found, err := routing{s}.NeverActive(ctx, profile, age)
	if err != nil {
		return nil, err
	}
	// Exclude multi-session conversations before listing candidates.
	lone, err := routing{s}.loneCandidates(ctx, found)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, candidate := range found {
		if _, ok := slices.BinarySearch(lone, candidate.ID); ok {
			ids = append(ids, candidate.ID)
		}
	}
	listed, err := s.listedByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := &sessionsv1.PruneResponse{}
	if request.GetDryRun() || len(ids) == 0 {
		out.Sessions = listed
		return out, nil
	}
	if allow != nil {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !allow(id) })
		if len(ids) == 0 {
			return out, nil
		}
	}
	pruned, err := routing{s}.pruneListed(ctx, profile, now()-age.Seconds(), ids)
	if err != nil && len(pruned.Deleted) == 0 {
		return nil, err
	}
	byID := map[string]*sessionsv1.Session{}
	for _, session := range listed {
		byID[session.GetId()] = session
	}
	// Synthesize minimal metadata for sessions deleted concurrently after listing.
	for _, id := range pruned.Deleted {
		session, ok := byID[id]
		if !ok {
			session = &sessionsv1.Session{Id: id, Profile: profile}
		}
		out.Sessions = append(out.Sessions, session)
	}
	out.Deleted, out.Routes, out.Owned = int32(pruned.Sessions), int32(pruned.Routes), int32(pruned.Skipped)
	out.DeletedIds = pruned.Removed
	return out, err
}

// neverActiveAge validates and parses the profile and retention duration for pruning never-active chat sessions.
func neverActiveAge(request *sessionsv1.PruneRequest) (string, time.Duration, error) {
	rest := cloneFilter(request.GetFilter())
	profile := rest.GetProfile()
	rest.Profile = ""
	if !proto.Equal(rest, &sessionsv1.Filter{}) {
		return "", 0, fault.Refuse(fault.ReasonInvalidParams, "never_active_days",
			"pruning never-active sessions only supports a profile filter")
	}
	days := request.GetNeverActiveDays()
	if math.IsNaN(days) || days < 0 {
		return "", 0, fault.Refuse(fault.ReasonInvalidParams, "never_active_days", "days must be >= 0")
	}
	age := time.Duration(math.MaxInt64)
	if days < float64(math.MaxInt64)/float64(neverActiveDay) {
		age = time.Duration(days * float64(neverActiveDay))
	}
	return profile, age, nil
}

// listedByID loads sessions in the requested ID order, omitting missing rows.
func (s *store) listedByID(ctx context.Context, ids []string) ([]*sessionsv1.Session, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	byID := map[string]*sessionsv1.Session{}
	for _, chunk := range chunks(ids) {
		list, err := s.candidates(ctx, db, []string{"s.id IN (" + marks(len(chunk)) + ")"}, strings2any(chunk))
		if err != nil {
			return nil, err
		}
		for _, session := range list {
			byID[session.GetId()] = session
		}
	}
	out := make([]*sessionsv1.Session, 0, len(ids))
	for _, id := range ids {
		if session, ok := byID[id]; ok {
			out = append(out, session)
		}
	}
	return out, nil
}
