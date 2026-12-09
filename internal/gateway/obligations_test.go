package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	processes "github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A connection that keeps what is posted through it and answers each send numbered from from on, and before to when to is set, with
// fail, posting nothing then
type flaky struct {
	mu       sync.Mutex
	posted   []string
	sends    int
	from, to int
	fail     error
}

func (f *flaky) Send(_ context.Context, chat Chat, message Outgoing) (Sent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends++
	if f.fail != nil && f.sends >= f.from && (f.to == 0 || f.sends < f.to) {
		return Sent{}, f.fail
	}
	f.posted = append(f.posted, chat.ID+" "+message.Text)
	return Sent{IDs: []string{"f" + strconv.Itoa(f.sends)}}, nil
}

func (f *flaky) Close() error { return nil }

// failing has every send from the from-th on fail with err, none for a nil err, counted from now
func (f *flaky) failing(from int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from, f.to, f.fail = f.sends+from, 0, err
}

// failingOnce has the next send fail with err and the ones after it go
func (f *flaky) failingOnce(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from, f.to, f.fail = f.sends+1, f.sends+2, err
}

// What was posted through the connection, oldest first
func (f *flaky) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posted)
}

// owedHost returns a host over a store of the test whose one connection posts through a flaky connection
func owedHost(t *testing.T) (*Gateway, *Link, *flaky, sessions.Deliveries) {
	t.Helper()
	g, link, _, _, cfg := routed(t)
	conn := &flaky{}
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return g, link, conn, store.Deliveries()
}

// owedAnswer has the user write in a direct chat and returns its route and the row of the answer the session wrote, which the chat was
// not sent yet
func owedAnswer(t *testing.T, g *Gateway, link *Link, user, text string) (*route, int64) {
	t.Helper()
	message := wrote(Chat{ID: "c-" + user, Kind: Direct}, user, text)
	session := talk(t, g, link, message)
	r := kept(t, g, link, message)
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	row, err := newest(g.ctx, store, session)
	if err != nil {
		t.Fatal(err)
	}
	return r, row
}

// owedFailed returns the failed answers of this process, failing the test when the store can't read them
func owedFailed(t *testing.T, deliveries sessions.Deliveries) []authority.FailedObligation {
	t.Helper()
	rows, err := deliveries.Failed(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// owedNone fails the test unless nothing is owed to a chat any more
func owedNone(t *testing.T, deliveries sessions.Deliveries) {
	t.Helper()
	if owners, err := deliveries.Owners(t.Context()); err != nil || len(owners) != 0 {
		t.Fatalf("answers are still owed by %q, %v", owners, err)
	}
}

// owedCut has a turn of the chat's session start, write answer when it is not empty and then be cut off by the stop of its icebath, as
// the admission ledger keeps such a turn: unknown after it started. The chat is noted as icebath notes it when it starts again. It
// returns the turn and the row the transcript ends on
func owedCut(t *testing.T, g *Gateway, link *Link, r *route, answer string) (authority.Admission, int64) {
	t.Helper()
	ctx := g.ctx
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	epoch, err := liveEpoch(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	ledger := store.Ledger()
	row, _, err := ledger.Admit(ctx, authority.Input{Epoch: epoch, Principal: authority.PrincipalMessaging.With("testapp"), Session: session,
		Request: "cut " + answer, Payload: map[string]any{"text": "write it"}})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, err := ledger.Claim(ctx, epoch, session, nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("the input was not claimed: %v", err)
	}
	if answer != "" {
		if err := store.Append(ctx, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: answer}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ledger.MarkUnknown(ctx, claimed.Fence(), row.ID, nil); err != nil {
		t.Fatal(err)
	}
	turn, err := ledger.Get(ctx, row.ID)
	if err != nil || turn == nil || turn.Status != authority.AdmissionUnknown {
		t.Fatalf("the cut turn reads %+v, %v", turn, err)
	}
	ends, err := newest(ctx, store, session)
	if err != nil {
		t.Fatal(err)
	}
	g.interrupted(ctx, link, r)
	return *turn, ends
}

// owedTurn returns the status of the turn in the admission ledger
func owedTurn(t *testing.T, g *Gateway, link *Link, id string) authority.AdmissionStatus {
	t.Helper()
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.Ledger().Get(g.ctx, id)
	if err != nil || turn == nil {
		t.Fatalf("the turn %s reads %+v, %v", id, turn, err)
	}
	return turn.Status
}

// The cursor and the progress of the route
func cursor(r *route) (int64, *progress, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Sent, r.Partly, r.behind
}

func TestObligationIDsAreStableAndApart(t *testing.T) {
	id := obligationID("agent:main:telegram:dm:1", "42", "hello")
	sum := sha256.Sum256([]byte("agent:main:telegram:dm:1|42|hello"))
	if id != hex.EncodeToString(sum[:])[:24] || len(id) != 24 {
		t.Fatalf("the id of an answer is %q", id)
	}
	if again := obligationID("agent:main:telegram:dm:1", "42", "hello"); again != id {
		t.Fatalf("the same answer has the ids %q and %q", id, again)
	}
	for _, other := range []string{obligationID("agent:main:telegram:dm:2", "42", "hello"), obligationID("agent:main:telegram:dm:1", "43", "hello"),
		obligationID("agent:main:telegram:dm:1", "42", "hello!")} {
		if other == id {
			t.Fatal("two answers share an id")
		}
	}
	if obligationRef(17) != "17" {
		t.Fatalf("a row is referred to as %q", obligationRef(17))
	}
}

func TestSendFailuresAreKeptByKind(t *testing.T) {
	gone := Refuse(errors.New("The chat is gone."))
	if failure := sendFailure(gone); failure != "refused: The chat is gone." || !refusedFailure(failure) || reconnectFailure(failure) {
		t.Fatalf("a send refused for good is kept as %q", failure)
	}
	flood := sendFailure(&Later{Err: errors.New("Too many requests."), Until: time.Now().Add(30 * time.Second)})
	if !authority.IsFlood(flood) || authority.FloodWait(flood) < 28*time.Second || authority.FloodWait(flood) > 30*time.Second {
		t.Fatalf("a send the rate limit refused is kept as %q", flood)
	}
	// A wait already over still waits a second, as the app asked for one
	if over := sendFailure(&Later{Err: errors.New("Wait."), Until: time.Now().Add(-time.Minute)}); authority.FloodWait(over) != time.Second {
		t.Fatalf("a wait already over is kept as %q", over)
	}
	if failure := sendFailure(ErrOffline); failure != reconnectOnly || !reconnectFailure(" SEND_PATH_DEGRADED ") || refusedFailure(failure) {
		t.Fatalf("a send with no connection is kept as %q", failure)
	}
	if failure := sendFailure(errors.New(" The server answered 502. ")); failure != "The server answered 502." {
		t.Fatalf("another failure is kept as %q", failure)
	}
	if failure := sendFailure(errors.New(" ")); failure == "" {
		t.Fatal("a failure without words is kept as none")
	}
}

func TestFailedAnswersAreDueByTheirFailure(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	flood := authority.FloodFailure(185 * time.Second)
	cases := []struct {
		failure  string
		attempts int
		due      time.Time
		ok       bool
	}{
		// A flood refusal keeps the wait of the app, whatever was spent
		{flood, 2, at.Add(185 * time.Second), true},
		{"Flood control exceeded. Retry in 40 seconds", 0, at.Add(40 * time.Second), true},
		// An answer whose send found no connection is due at once, and only a reconnect sends it
		{reconnectOnly, 1, at, true},
		// One the app refused for good is never due
		{"refused: Forbidden: bot was blocked by the user", 0, time.Time{}, false},
		// Any other backs off by the sends spent, and the last send is left to the sweep after a start
		{"The server answered 502.", 0, at.Add(30 * time.Second), true},
		{"The server answered 502.", 1, at.Add(2 * time.Minute), true},
		{"The server answered 502.", 2, time.Time{}, false},
		{"The server answered 502.", 3, time.Time{}, false},
	}
	for _, c := range cases {
		if due, ok := retryAt(at, c.failure, c.attempts); ok != c.ok || !due.Equal(c.due) {
			t.Errorf("an answer failed with %q after %d sends is due at %v, %v, want %v, %v", c.failure, c.attempts, due, ok, c.due, c.ok)
		}
	}
	if retrySleep(-time.Minute) != retrySlack || retrySleep(time.Minute) != time.Minute+retrySlack ||
		retrySleep(48*time.Hour) != retrySleepMost+retrySlack {
		t.Fatal("a retry timer sleeps for its deadline beyond its bounds")
	}
}

func TestTheRetryTimerWaitsForTheEarliestDueAnswerOfItsConnection(t *testing.T) {
	now := time.Now()
	row := func(platform, profile, failure string, attempts int, updated, created time.Duration) authority.FailedObligation {
		return authority.FailedObligation{Platform: platform, Profile: profile, LastError: failure, Attempts: attempts,
			Updated: now.Add(updated), Created: now.Add(created)}
	}
	rows := []authority.FailedObligation{
		row("telegram", "default", "boom", 0, -time.Second, -time.Minute),
		row("telegram", "default", authority.FloodFailure(5*time.Second), 1, -time.Second, -time.Minute),
		// Left to the sweeps: one only a reconnect sends, one refused for good, one past its runtime sends, one that used them up, one a
		// day old, and those of another chat app or profile
		row("telegram", "default", reconnectOnly, 0, -time.Hour, -time.Hour),
		row("telegram", "default", "refused: gone", 0, -time.Hour, -time.Hour),
		row("telegram", "default", "boom", 2, -time.Hour, -time.Hour),
		row("telegram", "default", authority.FloodFailure(time.Second), authority.ObligationMaxAttempts, -time.Hour, -time.Hour),
		row("telegram", "default", authority.FloodFailure(time.Second), 0, -time.Hour, -authority.ObligationStaleAfter-time.Minute),
		row("slack", "default", authority.FloodFailure(time.Second), 0, -time.Hour, -time.Hour),
		row("telegram", "bot", authority.FloodFailure(time.Second), 0, -time.Hour, -time.Hour),
	}
	due, ok := nextRetry(rows, "telegram", " ", now)
	if !ok || !due.Equal(now.Add(4*time.Second)) {
		t.Fatalf("the timer of the connection is due at %v, %v, want the flood refusal's end", due, ok)
	}
	if due, ok := nextRetry(rows[2:7], "telegram", "default", now); ok {
		t.Fatalf("answers the sweeps take up arm the timer for %v", due)
	}
	if due, ok := nextRetry(rows, "telegram", "bot", now); !ok || !due.Equal(now.Add(-time.Hour+time.Second)) {
		t.Fatalf("the timer of another profile is due at %v, %v", due, ok)
	}
}

func TestAnAnswerAFailedSendLeftIsTheLedgers(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	conn.failing(1, errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || rows[0].Platform != "testapp" || rows[0].Profile != "default" || rows[0].LastError != "The server answered 502." ||
		rows[0].Attempts != 0 {
		t.Fatalf("the failed answer is kept as %+v", rows)
	}
	// The chat counts as sent the answer, which the ledger sends again from where the post stopped, and the cursor tries nothing
	sent, partly, behind := cursor(r)
	if sent != row || partly == nil || partly.Message != row || !behind.IsZero() {
		t.Fatalf("the chat stands at %d, %+v, %v after the failed answer", sent, partly, behind)
	}
	if due, ok := nextRetry(rows, "testapp", "default", time.Now()); !ok || !due.Equal(rows[0].Updated.Add(30*time.Second)) {
		t.Fatalf("the failed answer is due at %v, %v", due, ok)
	}
	// Nothing is due yet, so the runtime sweep sends nothing and spends nothing
	conn.failing(1, nil)
	g.retry(g.ctx, link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("an answer was sent before it was due: %q", posted)
	}
	if again := owedFailed(t, deliveries); len(again) != 1 || again[0].Attempts != 0 {
		t.Fatalf("a sweep before the deadline left %+v", again)
	}
}

func TestAnAnswerWithNoConnectionGoesOutWithTheReconnectMarker(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	g.catchUp(g.ctx, link, r)
	if rows := owedFailed(t, deliveries); len(rows) != 1 || rows[0].LastError != reconnectOnly {
		t.Fatalf("an answer with no connection is kept as %+v", rows)
	}
	// Without a connection the reconnect sweep claims nothing, so nothing is spent
	g.retry(g.ctx, link)
	if rows := owedFailed(t, deliveries); len(rows) != 1 || rows[0].Attempts != 0 || rows[0].LastError != reconnectOnly {
		t.Fatalf("a sweep without a connection left %+v", rows)
	}
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	g.retry(g.ctx, link)
	posted := conn.all()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationReconnectedMarker)) ||
		!strings.HasSuffix(posted[0], "You said hi") {
		t.Fatalf("the reconnect sent %q", posted)
	}
	owedNone(t, deliveries)
	if _, partly, _ := cursor(r); partly != nil {
		t.Fatalf("the answer sent again keeps the progress %+v", partly)
	}
	r.mu.Lock()
	replied := slices.Clone(r.Replied)
	r.mu.Unlock()
	if !slices.Contains(replied, replyPost{ID: "f1", Message: row}) {
		t.Fatalf("the answer sent again is not kept as a reply: %+v", replied)
	}
}

func TestAnAnswerSentAgainGoesOnWhereItsPostStopped(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	// The marker fits one message and the answer does not
	link.Platform.Limit = 120
	text := strings.Repeat("word ", 40)
	r, row := owedAnswer(t, g, link, "u1", text)
	conn.failing(2, errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	first := conn.all()
	_, partly, _ := cursor(r)
	if len(first) != 1 || partly == nil || partly.Parts != 1 {
		t.Fatalf("the post that stopped sent %q and kept %+v", first, partly)
	}
	conn.failing(1, nil)
	r.mu.Lock()
	key, session := r.Key, r.Session
	r.mu.Unlock()
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := store.Messages(g.ctx, session, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	answer := messages[len(messages)-1]
	claim := authority.ClaimedObligation{Obligation: authority.Obligation{ID: obligationID(key, obligationRef(row), answer.GetText()),
		SessionKey: key, Platform: "testapp", Chat: "c-u1", Content: answer.GetText(), Profile: "default"}, Attempts: 1,
		NeedsMarker: true, Marker: authority.ObligationFloodMarker, Runtime: true}
	g.redeliver(g.ctx, link, claim)
	posted := conn.all()[1:]
	// The marker goes alone, and then the parts the chat does not have yet
	if len(posted) < 2 || posted[0] != "c-u1 "+strings.TrimSpace(authority.ObligationFloodMarker) || !strings.Contains(posted[1], "(2/") {
		t.Fatalf("the post went on with %q", posted)
	}
	owedNone(t, deliveries)
	if _, partly, _ := cursor(r); partly != nil {
		t.Fatalf("the finished post keeps %+v", partly)
	}
}

func TestAnAnswerTheAppRefusedForGoodIsNotTriedAgain(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	conn.failing(1, Refuse(errors.New("Forbidden: bot was blocked by the user.")))
	g.catchUp(g.ctx, link, r)
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || !refusedFailure(rows[0].LastError) {
		t.Fatalf("an answer refused for good is kept as %+v", rows)
	}
	if due, ok := nextRetry(rows, "testapp", "default", time.Now()); ok {
		t.Fatalf("an answer refused for good is due at %v", due)
	}
	if sent, partly, behind := cursor(r); sent != row || partly != nil || !behind.IsZero() {
		t.Fatalf("the chat stands at %d, %+v, %v after the refusal", sent, partly, behind)
	}
	conn.failing(1, nil)
	g.retry(g.ctx, link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("an answer refused for good was sent again: %q", posted)
	}
}

func TestAnAnswerTheRateLimitRefusedWaitsWhatTheAppAsked(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	conn.failing(1, &Later{Err: errors.New("Too many requests."), Until: time.Now().Add(time.Minute)})
	g.catchUp(g.ctx, link, r)
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || !authority.IsFlood(rows[0].LastError) {
		t.Fatalf("an answer the rate limit refused is kept as %+v", rows)
	}
	due, ok := nextRetry(rows, "testapp", "default", time.Now())
	if !ok || due.Before(rows[0].Updated.Add(58*time.Second)) || due.After(rows[0].Updated.Add(time.Minute)) {
		t.Fatalf("an answer the rate limit refused is due at %v, %v", due, ok)
	}
}

// A turn that wrote its answer before the stop cut it off is settled as the chat comes back, so it never runs again, and its answer is
// kept as owed: the chat's catching up sends the messages before it as any, and the boot sweep sends the answer once with the restart
// marker (upstream gateway/run_startup.py _ledger_crash_left_replies)
func TestAnAnswerCutOffByTheStopGoesOutWithTheRestartMarker(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, before := owedAnswer(t, g, link, "u1", "hi")
	turn, row := owedCut(t, g, link, r, "The answer of the cut turn")
	if kept := g.crashLeft(g.ctx, link, r); kept != row {
		t.Fatalf("the answer cut off by the stop was kept at %d, want %d", kept, row)
	}
	if status := owedTurn(t, g, link, turn.ID); status != authority.AdmissionTerminal {
		t.Fatalf("the turn whose answer is kept as owed reads %s, want it settled", status)
	}
	// A second look finds no turn cut off and keeps nothing twice, and the chat's catching up leaves the answer to the sweep
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 || link.crashedAt(r) != row {
		t.Fatalf("a second look kept %d, and the chat waits for %d", kept, link.crashedAt(r))
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("catching up sent %q, want the answer before the cut turn alone", posted)
	}
	if sent, _, _ := cursor(r); sent != row || before >= row {
		t.Fatalf("the chat stands at %d, want %d", sent, row)
	}
	g.swept(link)
	posted := conn.all()[1:]
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationRestartMarker)) ||
		!strings.HasSuffix(posted[0], "The answer of the cut turn") {
		t.Fatalf("the boot sweep sent %q", posted)
	}
	owedNone(t, deliveries)
}

// A turn cut off before it wrote its answer is left to be picked up again: the answer that ends the transcript is an earlier turn's, which
// the chat's catching up sends plainly, as it does a turn cut off whose answer the chat has. A chat noted as cut off whose turn the
// ledger no longer holds cut off keeps nothing (upstream gateway/run_startup.py _crash_left_reply)
func TestAnAnswerBeforeTheCutTurnIsNotKeptAsOwed(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	turn, ends := owedCut(t, g, link, r, "")
	if ends != row {
		t.Fatalf("the transcript ends on %d, want the earlier answer %d", ends, row)
	}
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 {
		t.Fatalf("an answer written before the cut turn started was kept at %d", kept)
	}
	if status := owedTurn(t, g, link, turn.ID); status != authority.AdmissionUnknown {
		t.Fatalf("a turn cut off before its answer reads %s, want it left to be picked up", status)
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("catching up sent %q", posted)
	}
	owedNone(t, deliveries)

	// Another chat has the answer of a turn cut off after it wrote it, so the turn is settled and nothing is kept
	other, _ := owedAnswer(t, g, link, "u2", "hey")
	sent, answer := owedCut(t, g, link, other, "Sent before the stop")
	g.catchUp(g.ctx, link, other)
	if kept := g.crashLeft(g.ctx, link, other); kept != 0 || owedTurn(t, g, link, sent.ID) != authority.AdmissionTerminal {
		t.Fatalf("an answer the chat has was kept at %d, or its turn was left cut off", kept)
	}
	if at, _, _ := cursor(other); at != answer || !slices.Equal(conn.all()[1:], []string{"c-u2 You said hey", "c-u2 Sent before the stop"}) {
		t.Fatalf("the chat stands at %d with %q", at, conn.all())
	}
	owedNone(t, deliveries)

	// A chat still noted as cut off whose turn settled since keeps nothing
	other.mu.Lock()
	other.ResumePending = time.Now()
	other.mu.Unlock()
	if kept := g.crashLeft(g.ctx, link, other); kept != 0 {
		t.Fatalf("a chat whose turn settled kept %d", kept)
	}
}

func TestAnAnswerOfAChatWhoseReplyWasNotCutOffIsSentPlainly(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 {
		t.Fatalf("an answer of a reply that was not cut off was kept at %d", kept)
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("the chat was sent %q", posted)
	}
	owedNone(t, deliveries)
}

func TestABootClaimWhoseConnectionWentWaitsForTheReconnect(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	g.catchUp(g.ctx, link, r)
	_, row := owedCut(t, g, link, r, "The answer of the cut turn")
	if kept := g.crashLeft(g.ctx, link, r); kept != row {
		t.Fatalf("the answer cut off by the stop was kept at %d, want %d", kept, row)
	}
	conn.mu.Lock()
	conn.posted = nil
	conn.mu.Unlock()
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	g.swept(link)
	// The claim found no connection, so it spent nothing and waits for the reconnect as this process's own
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || rows[0].Attempts != 0 || rows[0].LastError != reconnectOnly {
		t.Fatalf("the unsent claim is kept as %+v", rows)
	}
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	g.swept(link)
	posted := conn.all()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationReconnectedMarker)) {
		t.Fatalf("the reconnect sent %q", posted)
	}
	owedNone(t, deliveries)
}

func TestAPendingAnswerOfAStoppedProcessIsSentPlainly(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	// Another process opens the same store, records an answer and stops
	dir := link.Config.Dir()
	cfg := config.New(dir)
	other, err := processes.Join(dir, processes.Process{Purpose: processes.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	host := sessions.New(cfg, nil)
	host.Running(other)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	store, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	key := r.Key
	r.mu.Unlock()
	left := authority.Obligation{ID: "o-left", SessionKey: key, Platform: "testapp", Chat: "c-u1", Content: "Left by a stopped process",
		Profile: "default"}
	if err := store.Deliveries().Record(t.Context(), left); err != nil {
		t.Fatal(err)
	}
	// While its process runs, the answer is its own
	g.swept(link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("an answer of a running process was sent: %q", posted)
	}
	other.Close()
	g.swept(link)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 Left by a stopped process" {
		t.Fatalf("the boot sweep sent %q", posted)
	}
	owedNone(t, deliveries)
}
