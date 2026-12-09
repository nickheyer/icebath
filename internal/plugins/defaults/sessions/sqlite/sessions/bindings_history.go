package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// History control decides who may edit a session that has no receipt of its own: an imported or restored session, or the unrouted
// history of a local surface. An import binds the sessions it creates to its actor. A history claim inside a receipted change binds
// such a session to the actor that edits it first. The delete walk (deleteTargets in guards.go) asks sameHistoryOwner whether a member
// of a chain is history the owner of the deleted session controls. Stored owner stamps and bindings are read through the caller's
// OwnerRule

// claimRow is what the authorization of a history edit reads from the row of a session
type claimRow struct {
	// Source is the surface that created the session and Surface the surface it is on now
	Source, Surface string
	// User is the owner stamp of the row, empty for none
	User string
	// Profile is the profile the session belongs to
	Profile string
	// Key, Chat and Origin are the route columns, each empty for none
	Key, Chat, Origin string
}

// routed reports a session key, a chat id or an origin. An import strips routes, so a routed row is a native or API transcript and
// never history, whatever import metadata it carries
func (r claimRow) routed() bool {
	return r.Key != "" || r.Chat != "" || r.Origin != ""
}

// history reports a row that is owner history when it has no route: the row of a local surface, which a native resume adopts and which
// takes a sidebar edit, or the row of an import
func (r claimRow) history() bool {
	return authority.LocalSource(r.Surface) || r.Surface == importSource || r.Source == importSource
}

// readClaimRow returns what the authorization of a history edit reads of the session, and false when the store has no such session
func readClaimRow(ctx context.Context, q querier, session string) (claimRow, bool, error) {
	var r claimRow
	err := q.QueryRowContext(ctx, `SELECT source, surface, COALESCE(user_id, ''), profile, COALESCE(session_key, ''), COALESCE(chat_id, ''),
		COALESCE(origin_json, '') FROM sessions WHERE id = ?`, session).Scan(&r.Source, &r.Surface, &r.User, &r.Profile, &r.Key, &r.Chat, &r.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return claimRow{}, false, nil
	}
	return r, err == nil, err
}

// historyBinding returns the stored history-control binding of the session exactly as it was written, and false when there is none
func historyBinding(ctx context.Context, q querier, session string) (string, bool, error) {
	var binding string
	err := q.QueryRowContext(ctx, `SELECT binding FROM history_controls WHERE session_id = ?`, session).Scan(&binding)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return binding, err == nil, err
}

// importHistoryControl binds the sessions an import created to the actor, inside the import's write and after their rows were inserted,
// since a binding names its session's row. Each binding is the ControlBinding of the actor's profile and subject, so the importer may
// edit the history it brought in and nobody else may. A session that already has a binding fails the write, because an import creates
// every session it binds
func importHistoryControl(ctx context.Context, tx *sql.Tx, actor authority.HistoryActor, ids []string) error {
	binding := authority.ControlBinding(actor.Profile, actor.Subject)
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_controls (session_id, binding) VALUES (?, ?)`, id, binding); err != nil {
			return err
		}
	}
	return nil
}

// authorizeHistory authorizes a history edit of the session by the actor and reports whether the session is history at all. A missing
// or routed row is not history. A stored binding decides alone: it must name the actor's subject under the rule, and its profile half
// is never compared, so a store that moved with its home keeps its bindings. Otherwise a row that is neither local history nor an import
// is not history, a user stamp that does not belong to the subject is refused, and an actor that may not create sessions is refused.
// With claim, the session is bound to the actor in the caller's write, which a receipted change runs as its history claim
func authorizeHistory(ctx context.Context, q querier, actor authority.HistoryActor, session string, claim bool,
	rule *authority.OwnerRule) (bool, error) {
	row, found, err := readClaimRow(ctx, q, session)
	if err != nil || !found || row.routed() {
		return false, err
	}
	saved, bound, err := historyBinding(ctx, q, session)
	switch {
	case err != nil:
		return false, err
	case bound && !authority.BindingNames(saved, actor.Subject, rule):
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "the history of this session is bound to another owner")
	case bound:
		return true, nil
	case !row.history():
		return false, nil
	case row.User != "" && !authority.SameOwner(row.User, actor.Subject, rule):
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "the history of this session belongs to another owner")
	case !actor.MayCreate:
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "only a caller that may create sessions may take up history")
	case claim:
		if _, err := q.ExecContext(ctx, `INSERT INTO history_controls (session_id, binding) VALUES (?, ?)`, session,
			authority.ControlBinding(actor.Profile, actor.Subject)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// sameHistoryOwner reports whether the member of a chain is history that the authorizer of the anchor controls, which the delete walk
// asks before a compression step joins the sessions a delete removes. A missing anchor or member is not. A real continuation copies the
// route columns of its parent, so a routed member must carry the anchor's exact user stamp, session key and chat id. A member without a
// route needs a history-control binding that agrees with the anchor's under the rule, two absent bindings agreeing, so a bound anchor
// never reaches unbound rows. A bound member that agrees is the same history. An unbound member must also be local or imported history,
// or have the surface of an anchor that has no route itself, which is the compression chain of an old scheduled run or subagent shown
// as one chat, and its user stamp must be empty or name the same owner as the anchor's
func sameHistoryOwner(ctx context.Context, q querier, anchor, member string, rule *authority.OwnerRule) (bool, error) {
	from, found, err := readClaimRow(ctx, q, anchor)
	if err != nil || !found {
		return false, err
	}
	row, found, err := readClaimRow(ctx, q, member)
	if err != nil || !found {
		return false, err
	}
	if row.routed() {
		return sameRoute(ctx, q, anchor, member)
	}
	binding, err := storedBinding(ctx, q, member)
	if err != nil {
		return false, err
	}
	anchored, err := storedBinding(ctx, q, anchor)
	if err != nil {
		return false, err
	}
	switch {
	case !authority.BindingsAgree(binding, anchored, rule):
		return false, nil
	case binding != nil:
		return true, nil
	}
	peer := row.Surface == from.Surface && !from.routed()
	return (row.history() || peer) && (row.User == "" || authority.OwnersAgree(row.User, from.User, rule)), nil
}

// sameRoute reports whether the member carries the anchor's exact user stamp, session key and chat id, column by column as the rows
// store them. A column without a value equals only another without one, so a stored empty stamp and an absent stamp differ. A missing
// anchor or member carries nothing
func sameRoute(ctx context.Context, q querier, anchor, member string) (bool, error) {
	var same bool
	err := q.QueryRowContext(ctx, `SELECT a.user_id IS m.user_id AND a.session_key IS m.session_key AND a.chat_id IS m.chat_id
		FROM sessions a, sessions m WHERE a.id = ? AND m.id = ?`, anchor, member).Scan(&same)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return same, err
}

// storedBinding returns the stored history-control binding of the session, and nil when there is none, the form BindingsAgree reads
func storedBinding(ctx context.Context, q querier, session string) (*string, error) {
	binding, bound, err := historyBinding(ctx, q, session)
	if err != nil || !bound {
		return nil, err
	}
	return &binding, nil
}

// requireHistoryClaim is the claim check that runs before a history authorization when the caller has the native transport registry's
// answer: knowing the id of old history confers nothing, so an unbound row needs its owner or the registry. A missing or routed row, a
// row with a binding, which the authorization checks, and a row of the actor's profile whose user stamp belongs to the actor pass. Any
// other row passes only when native is true, and is refused otherwise
func requireHistoryClaim(ctx context.Context, q querier, actor authority.HistoryActor, session string, native bool,
	rule *authority.OwnerRule) error {
	row, found, err := readClaimRow(ctx, q, session)
	if err != nil || !found || row.routed() {
		return err
	}
	_, bound, err := historyBinding(ctx, q, session)
	switch {
	case err != nil || bound:
		return err
	case row.Profile == actor.Profile && row.User != "" && authority.SameOwner(row.User, actor.Subject, rule):
		return nil
	case !native:
		return fault.Refuse(fault.ReasonPermissionDenied, "session_id",
			"only the owner of this history or a client of its own transport may take it up")
	}
	return nil
}

// AuthorizeHistory authorizes a history edit in one read: the claim check first when the caller has the native transport registry's
// answer, then the authorization, which writes nothing
func (b bindings) AuthorizeHistory(ctx context.Context, check authority.HistoryCheck, owner *authority.OwnerRule) (bool, error) {
	actor := authority.NewHistoryActor(check.Profile, check.Subject, check.MayCreate)
	db, done, err := b.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	if check.Native != nil {
		if err := requireHistoryClaim(ctx, db, actor, check.Session, *check.Native, owner); err != nil {
			return false, typed(err, check.Session)
		}
	}
	allowed, err := authorizeHistory(ctx, db, actor, check.Session, false, owner)
	return allowed, typed(err, check.Session)
}

// HistoryBinding returns the stored history-control binding of the session exactly as it was written, and false when there is none
func (b bindings) HistoryBinding(ctx context.Context, session string) (string, bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return historyBinding(ctx, db, session)
}
