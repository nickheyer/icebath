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

	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// pruneBatch is the most sessions one write of a sweep removes, so the writes of other processes get the store between two of them. A
	// conversation with more sessions goes whole in a write of its own
	pruneBatch = 200
	// emptyAge is how long an empty session sits, since it started and since it was last active, before the empty sweep removes it
	emptyAge = 24 * time.Hour
	// nativeInputs is the folder among the documents of a profile that keeps the files its inputs named, each in a folder named by the
	// SHA-256 digest of its bytes
	nativeInputs = "native-inputs"
	// neverActiveDay is the length of one day of PruneRequest.never_active_days
	neverActiveDay = 24 * time.Hour
	// cleanUpInstance names the epoch that a clean-up of listed sessions begins when this process has none yet
	cleanUpInstance = "prune"
	// ghostSurface is the surface of the sessions the ghost sweep removes: terminal app sessions that ended with no title and no message
	ghostSurface = "tui"
)

// staleOpenSources are the sources whose open sessions with no message the empty sweep removes: work that a schedule, a board, a subagent
// run, a tool or a rescue started. The terminal app, the command line, the API server and an editor keep an open empty session between
// turns, so theirs stay
var staleOpenSources = []string{"cron", "kanban", sessions.SourceSubagent, "tool", recoveredSource}

// errOwnedPrune refuses a prune, and its estimate, whose filter takes the sessions a live process runs
var errOwnedPrune = errors.New("Deleting never takes a session a terminal or the server runs now. Archive it instead.")

// unpinnedSQL returns the SQL condition that no session of the conversation of the session row under the alias is pinned. A pin on any
// segment keeps the whole conversation: the segments a summary continued and the ones that continue it alike
func unpinnedSQL(alias string) string {
	return `NOT EXISTS (SELECT 1 FROM sessions p WHERE p.pinned = 1 AND p.conversation_id = ` + alias + `.conversation_id AND (` + alias +
		`.conversation_id <> '' OR p.id = ` + alias + `.id))`
}

// mediaRoot returns the retained media root of the profile: the folder among its documents where the files its inputs named are kept, each
// under the digest of its bytes, made whole with the links of the part of it that is there followed, as the checks of a hosted document
// compare it. A sweep records the hosted documents of the inputs it retires under it
func (s *store) mediaRoot(profile string) string {
	return fsx.Resolved(filepath.Join(s.config.ProfileDir(profile), filepath.FromSlash(mediacache.Documents), nativeInputs))
}

// selection builds the conditions and arguments over alias s that pick the sessions for a prune or archive. It takes the newest session in
// each conversation the filter matches. A session that a live process runs counts only when the filter includes owned sessions, an archived
// session only when the filter includes archived sessions, and a conversation with a pinned session only when the filter includes pinned
// sessions. A prune or archive takes every session in a selected conversation
func (s *store) selection(f *sessionsv1.Filter, keys []string) ([]string, []any) {
	// The recency bounds read the most recent trusted time of a session, its activity or its newest message time, as lastActive gives it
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

// candidates returns the sessions that match the conditions, least recently active first and then earliest started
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

// spared counts the matching sessions that a rule spares: first the sessions a live process runs, then the sessions of a pinned conversation.
// The more conditions narrow every count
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

// selected returns the sessions the filter selects and the owned and pinned counts that the rules spare, all of them narrowed by the more
// conditions over alias s. It opens the read database once for every query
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

// Prune lists the conversations the filter selects, by the newest session of each, and deletes them unless the request is a dry run. A
// request with never_active_days set prunes the chat app sessions that never ran a turn instead. A filter that names ids is the clean-up
// of a listing: each listed conversation goes through the runtime delete of its newest session, as a delete by its user does. Any other
// prune is a sweep: it deletes the listed conversations in writes of at most pruneBatch sessions, each write checking the filter again,
// so a conversation pinned or changed since the listing stays, and leaving out a conversation that another live process runs, that a
// turn lease or summary lock holds, or that has live work, which it reports as skipped. Each swept session gets a sweep's marker, which
// ages out at the retry horizon, and the inputs it kept record their media under the media root of its profile. Every prune that is
// not a dry run then deletes the tombstones past the retry horizon. A sweep that another writer keeps from the store after some writes
// committed stops there and answers what it deleted. When a later write fails in any other way, Prune returns the error together with
// the response of what the writes before it deleted.
func (s *store) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if request.NeverActiveDays != nil {
		return s.pruneNeverActive(ctx, request)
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
	if len(f.GetIds()) > 0 {
		return s.cleanUp(ctx, f, out)
	}
	return s.sweep(ctx, f, keys, out)
}

// swept is what one write of a sweep did: the sessions it removed, by the profile each one was on as the rows went, the listed newest
// sessions of the conversations it removed, and those of the conversations it left because something holds them
type swept struct {
	removed, tips, skipped []string
	byProfile              map[string][]string
}

// sweep deletes the conversations of the listed sessions in out in batches, fills out with what it deleted and skipped, and then deletes
// the tombstones past the retry horizon
func (s *store) sweep(ctx context.Context, f *sessionsv1.Filter, keys []string, out *sessionsv1.PruneResponse) (*sessionsv1.PruneResponse,
	error) {
	listed := out.GetSessions()
	out.Sessions = nil
	byID := map[string]*sessionsv1.Session{}
	// conversations names the listed newest session of the conversation of each session to delete, read before any write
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
				log.Warn().Int("deleted", len(removed)).Msg("The session prune stopped early, because another writer kept the session database " +
					"busy. Its next run deletes the rest")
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
		// Every prune reaps the tombstones that aged past the retry horizon, also one that deleted nothing
		if err := s.write(ctx, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) }); err != nil {
			if len(removed) == 0 || !errors.Is(err, fault.ErrContention) {
				failure = err
			} else {
				log.Warn().Int("deleted", len(removed)).Msg("The session prune left its tombstone cleanup to its next run, because another " +
					"writer kept the session database busy")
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

// sweepBatch removes, in one write, the conversations of the listed newest sessions that the filter still selects. It leaves a
// conversation that another live process runs or made, or that a turn lease or a summary lock holds, and retireSwept leaves one with live
// work, so each conversation goes whole or stays whole, and the ones left count as skipped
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
		// conversation names the newest session of the conversation of each session, as the write reads the conversations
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

// held reports whether something keeps the sessions of a conversation from a sweep inside its write: another live process runs or made one
// of them, or a live turn lease or summary lock holds one. A dead owner's claim on a session is released on the way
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

// retireSwept fences the sessions a sweep may remove inside its write with retirePrunable, which asks keep, and returns the ones it
// fenced. Each input of a fenced session records the media it named under the media root of the profile the session is on: the
// retirement records them under the root of the profile of the first session, and the inputs of sessions on other profiles are read before
// it and recorded under their own roots once it fenced them, before their rows go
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

// storedMedia reads the media references that the inputs of the session name, the hosted documents among them under root, while the ledger
// still holds the inputs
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

// wholeConversations returns the keep filter of a sweep that removes conversations whole: it keeps a session only while every session of
// its conversation, which conversation names for each session, is among the sessions it is given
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

// keepContinued returns the keep filter of the ghost sweep: a session that a continuation outside the sessions it is given continues is
// kept, so no conversation loses an older segment while a newer one stays. retirePrunable asks it again until it keeps every session it is
// given, so a session under a kept one is kept too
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

// batches packs the sessions into groups of at most pruneBatch, one write each, in the order of ids, keeping the sessions of one
// conversation together: conversations names the conversation of each session, and a session it does not name is a conversation of its
// own. A conversation with more than pruneBatch sessions is a group of its own, never split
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

// cleanUp deletes the conversations of a listing: the listed newest sessions in out, which the filter selects among the ids it names. Each
// goes through the runtime delete of its session as a delete by its user does, under the revision and generation read just before it, so
// it takes what a delete of the session reaches, retires the ids for good, and records the media of the inputs it kept under the media root
// of its profile. A conversation pinned since the listing refuses session_pinned and counts as pinned, unless the filter takes pinned
// sessions. One that changed since that read, that another live process runs, or that a turn, a summary or live work holds counts as
// skipped. One deleted meanwhile counts nowhere. Any other failure ends the clean-up, and the response of what it deleted before comes
// back with the error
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
	// The consent of a clean-up covers the pinned conversations only when the filter takes them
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
	// Every prune reaps the tombstones that aged past the retry horizon, also one that deleted nothing
	if err := s.write(ctx, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) }); err != nil {
		if out.GetDeleted() == 0 || !errors.Is(err, fault.ErrContention) {
			return finish(err)
		}
		log.Warn().Int32("deleted", out.GetDeleted()).Msg("The session clean-up left its tombstone cleanup to the next prune, because " +
			"another writer kept the session database busy")
	}
	return finish(nil)
}

// cleanUpHeld reports whether a delete of a clean-up failed because something holds the conversation or it changed since it was read: a
// turn lease or summary lock, another live process, live work, or a new revision or generation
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

// cleanUpEpoch returns the epoch of this process on the store, beginning one when it has none
func (s *store) cleanUpEpoch(ctx context.Context) (authority.Epoch, error) {
	epochs := s.Epochs()
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, cleanUpInstance)
}

// counters reads the runtime revision and generation of the session, and false when the store no longer has it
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

// emptyRule is one sweep of empty sessions: the condition over alias s that picks them, with its arguments, and whether a session stays
// while a continuation of it stays
type emptyRule struct {
	where   string
	args    []any
	chained bool
}

// ghostRule picks the terminal app sessions of the profile, or of every profile for an empty one, that ended with no title and no stored
// message and started before the empty age
func ghostRule(profile string) emptyRule {
	return emptyRule{where: surfaceOf("s") + ` = ? AND COALESCE(s.title, '') = '' AND s.ended_at IS NOT NULL AND s.started_at < ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`,
		args: []any{ghostSurface, now() - emptyAge.Seconds(), profile, profile}, chained: true}
}

// staleOpenRule picks the open sessions of staleOpenSources of the profile, or of every profile for an empty one, with no title and no
// stored message, outside a pinned conversation, that started and were last active before the empty age
func staleOpenRule(profile string) emptyRule {
	cutoff := now() - emptyAge.Seconds()
	listed := marks(len(staleOpenSources))
	args := append(strings2any(staleOpenSources), strings2any(staleOpenSources)...)
	return emptyRule{where: `s.ended_at IS NULL AND ` + unpinnedSQL("s") + ` AND COALESCE(s.title, '') = '' AND (s.source IN (` + listed +
		`) OR ` + surfaceOf("s") + ` IN (` + listed + `)) AND s.started_at < ? AND ` + lastActive("s") + ` < ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`,
		args: append(args, cutoff, cutoff, profile, profile)}
}

// emptySwept is what one empty sweep removed, or found on a dry run: the ended terminal app sessions with no message, the open sessions of
// fire-driven sources with no message, and whether another writer kept the store busy before the sweep was through
type emptySwept struct {
	Ghosts, StaleOpen []string
	StoppedEarly      bool
}

// SweepEmpty removes the empty sessions left behind on the profile of the request, or on every profile for an empty one, and lists them
// on a dry run: terminal app sessions that ended with no title and no message, and open sessions with no title and no message that a
// schedule, a board, a subagent run, a tool or a rescue started, each a day after it started and was last active. Each goes as the prune
// sweeps a session, in writes of at most pruneBatch sessions that check each one again; a session that another live process runs, that a
// turn lease or a summary lock holds, or that has live work stays, and a terminal app session stays while a continuation of it stays. A
// later write that fails after some committed tells what went before it and then returns its error.
func (s *store) SweepEmpty(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	found, err := s.Sweep(ctx, &sessionsv1.SweepRequest{Profile: r.GetProfile(), DryRun: r.GetDryRun()})
	if found == nil {
		return err
	}
	ghosts, open := len(found.GetGhosts()), len(found.GetStaleOpen())
	if err == nil && ghosts+open == 0 {
		return &sessions.Unneeded{Text: "No empty session is old enough to remove."}
	}
	what := fmt.Sprintf("%s of the terminal app that ended with no message and %s of schedules, boards, subagents, tools or rescues "+
		"left open with no message", strs.Count(ghosts, "session"), strs.Count(open, "session"))
	if r.GetDryRun() {
		progress("The sweep would remove "+what+". Run it without a dry run to remove them.", sessions.ToneGood)
		return nil
	}
	if err != nil {
		progress("Removed "+what+" before the sweep failed.", sessions.ToneWarn)
		return err
	}
	if found.GetStoppedEarly() {
		progress("Removed "+what+", and stopped there because another writer kept the database busy. Run the sweep again for the rest.",
			sessions.ToneWarn)
		return nil
	}
	progress("Removed "+what+".", sessions.ToneGood)
	return nil
}

// Estimate measures, before anything is deleted, what the prune of the request would delete: how many sessions it takes and the stored
// bytes of their messages, beside every session and every stored message byte of the store, the bytes only when it takes a session.
// Without whole it counts the newest session of each conversation the prune takes. With whole it counts every session the prune deletes
// with them: each whole conversation of a sweep, and everything the runtime delete of each session reaches for the clean-up of listed ids
// and for the prune of the chat app sessions that never ran a turn, which takes those that are each their whole conversation. A message
// row's size is the stored length of each text and binary column the file declares, active and inactive rows alike
func (s *store) Estimate(ctx context.Context, request *sessionsv1.PruneRequest, whole bool) (*sessionsv1.PruneEstimate, error) {
	f := cloneFilter(request.GetFilter())
	neverActive := request.NeverActiveDays != nil
	// ids are the sessions taken when they are read one by one rather than picked in the SQL of the estimate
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
		// An empty list is the JSON array, since json_each reads null as one row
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

// deleteReach returns the sessions that the runtime deletes of the sessions take one after the other, each id once: what the delete walk
// of each one reaches, and nothing for a session an earlier delete took along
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

// messageBytes returns the SQL sum, over the message row under alias m, of the stored length of each text, binary or untyped column that
// the messages table of the file declares, so a column added later counts too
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

// CountPrune counts, in one read and before the prune runs, what the prune of the filter matches: the conversations it takes by their
// newest session, the matching ones it leaves because a live process runs them, none when the filter takes those, and the matching ones a
// pin on any of their sessions keeps from it, counted also when the filter takes pinned sessions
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

// Sweep removes the empty sessions that SweepEmpty removes, on the profile of the request or on every profile for an empty one, or lists
// them on a dry run, and answers them by kind. A later write that fails after some committed returns its error with what went before it
func (s *store) Sweep(ctx context.Context, request *sessionsv1.SweepRequest) (*sessionsv1.SweepResponse, error) {
	found, err := s.sweepEmpty(ctx, request.GetProfile(), request.GetDryRun())
	if err != nil && (request.GetDryRun() || len(found.Ghosts)+len(found.StaleOpen) == 0) {
		return nil, err
	}
	return &sessionsv1.SweepResponse{Ghosts: found.Ghosts, StaleOpen: found.StaleOpen, StoppedEarly: found.StoppedEarly}, err
}

// sweepEmpty runs the ghost sweep and then the sweep of open empty sessions on the profile, or on every profile for an empty one, and only
// lists what each finds on a dry run. A sweep that stopped early ends it, so the next run takes up the rest
func (s *store) sweepEmpty(ctx context.Context, profile string, dryRun bool) (emptySwept, error) {
	var out emptySwept
	var err error
	if out.Ghosts, out.StoppedEarly, err = s.sweepRows(ctx, ghostRule(profile), dryRun); err != nil || out.StoppedEarly {
		return out, err
	}
	out.StaleOpen, out.StoppedEarly, err = s.sweepRows(ctx, staleOpenRule(profile), dryRun)
	return out, err
}

// sweepRows removes the sessions the rule picks, read first and then checked again in each write of at most pruneBatch sessions, the
// sessions of one conversation in one write. A session that another live process runs or made, or that a turn lease or summary lock holds,
// stays, and retireSwept leaves one with live work. It returns the sessions it removed, or the ones it found on a dry run, and whether
// another writer kept the store busy after a write committed, which stops it there. After the writes the watchers and the delete hooks
// hear about the removed sessions, also when a later write failed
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
			// A conversation larger than one IN list goes whole in its batch, so the check runs over the batch in lists of chunks' size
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
				log.Warn().Int("deleted", len(removed)).Msg("The sweep of empty sessions stopped early, because another writer kept the " +
					"session database busy. Its next run removes the rest")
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

// pruneNeverActive deletes the chat app sessions of the filter's profile that never ran a turn, started more than the request's days ago
// and are each their whole conversation, or lists them on a dry run, oldest started first. Owned counts the sessions a live turn or
// summary kept, and Routes the chat routes that went with the deleted sessions. The request is read by neverActiveAge. A failure of the
// route sweep after the delete committed comes back with the response of what it deleted
func (s *store) pruneNeverActive(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	profile, age, err := neverActiveAge(request)
	if err != nil {
		return nil, err
	}
	found, err := routing{s}.NeverActive(ctx, profile, age)
	if err != nil {
		return nil, err
	}
	// The prune leaves a session that is not its whole conversation, so the listing leaves it out too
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
	pruned, err := routing{s}.PruneNeverActive(ctx, profile, age)
	if err != nil && len(pruned.Deleted) == 0 {
		return nil, err
	}
	byID := map[string]*sessionsv1.Session{}
	for _, session := range listed {
		byID[session.GetId()] = session
	}
	// A session the listing did not see, which the prune's own read found, is named by its id and profile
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

// neverActiveAge reads the profile and the age of a prune of the chat app sessions that never ran a turn. A filter that sets anything
// besides its profile is refused, because the two prunes pick sessions in different ways, and so is a count of days that is negative or
// not a number. Infinite days are the longest age, which no session reaches
func neverActiveAge(request *sessionsv1.PruneRequest) (string, time.Duration, error) {
	rest := cloneFilter(request.GetFilter())
	profile := rest.GetProfile()
	rest.Profile = ""
	if !proto.Equal(rest, &sessionsv1.Filter{}) {
		return "", 0, fault.Refuse(fault.ReasonInvalidParams, "never_active_days",
			"a prune of sessions that never ran a turn takes no filter but the profile")
	}
	days := request.GetNeverActiveDays()
	if math.IsNaN(days) || days < 0 {
		return "", 0, fault.Refuse(fault.ReasonInvalidParams, "never_active_days", "the days must be a number of 0 or more")
	}
	age := time.Duration(math.MaxInt64)
	if days < float64(math.MaxInt64)/float64(neverActiveDay) {
		age = time.Duration(days * float64(neverActiveDay))
	}
	return profile, age, nil
}

// listedByID returns the sessions with the ids in the order of the ids, leaving out an id the store no longer has, in one read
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
