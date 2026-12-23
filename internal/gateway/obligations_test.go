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

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// flaky is a mock connection that records sent messages and optionally fails sends in [from, to).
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

// failing causes sends starting at the from-th upcoming send to fail with err (nil clears failure).
func (f *flaky) failing(from int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from, f.to, f.fail = f.sends+from, 0, err
}

// failingOnce causes only the next send to fail with err.
func (f *flaky) failingOnce(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from, f.to, f.fail = f.sends+1, f.sends+2, err
}

// all returns all posted messages in send order.
func (f *flaky) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posted)
}

// owedHost sets up a test gateway with a flaky mock connection and returns its delivery store.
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

// owedAnswer creates a direct-chat turn with an unsent assistant reply and returns its route and row ID.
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

// owedFailed returns all failed obligations for this process.
func owedFailed(t *testing.T, deliveries sessions.Deliveries) []authority.FailedObligation {
	t.Helper()
	rows, err := deliveries.Failed(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// owedNone fails the test if any delivery obligations remain open.
func owedNone(t *testing.T, deliveries sessions.Deliveries) {
	t.Helper()
	if owners, err := deliveries.Owners(t.Context()); err != nil || len(owners) != 0 {
		t.Fatalf("unexpected open obligations: owners=%q, err=%v", owners, err)
	}
}

// owedCut simulates an interrupted turn (with optional assistant reply) and marks the route for startup recovery.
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
		t.Fatalf("Claim failed: %v", err)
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
		t.Fatalf("unexpected turn state: %+v, %v", turn, err)
	}
	ends, err := newest(ctx, store, session)
	if err != nil {
		t.Fatal(err)
	}
	g.interrupted(ctx, link, r)
	return *turn, ends
}

// owedTurn returns the admission ledger status for turn id.
func owedTurn(t *testing.T, g *Gateway, link *Link, id string) authority.AdmissionStatus {
	t.Helper()
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.Ledger().Get(g.ctx, id)
	if err != nil || turn == nil {
		t.Fatalf("turn %s = %+v, %v", id, turn, err)
	}
	return turn.Status
}

// cursor returns r's sent row, partial delivery progress, and backoff deadline.
func cursor(r *route) (int64, *progress, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Sent, r.Partly, r.behind
}

func TestObligationIDsAreStableAndApart(t *testing.T) {
	id := obligationID("agent:main:telegram:dm:1", "42", "hello")
	sum := sha256.Sum256([]byte("agent:main:telegram:dm:1|42|hello"))
	if id != hex.EncodeToString(sum[:])[:24] || len(id) != 24 {
		t.Fatalf("unexpected obligationID %q", id)
	}
	if again := obligationID("agent:main:telegram:dm:1", "42", "hello"); again != id {
		t.Fatalf("non-deterministic obligationID: %q vs %q", id, again)
	}
	for _, other := range []string{obligationID("agent:main:telegram:dm:2", "42", "hello"), obligationID("agent:main:telegram:dm:1", "43", "hello"),
		obligationID("agent:main:telegram:dm:1", "42", "hello!")} {
		if other == id {
			t.Fatal("distinct inputs produced colliding obligation IDs")
		}
	}
	if obligationRef(17) != "17" {
		t.Fatalf("obligationRef(17) = %q, want 17", obligationRef(17))
	}
}

func TestSendFailuresAreKeptByKind(t *testing.T) {
	gone := Refuse(errors.New("The chat is gone."))
	if failure := sendFailure(gone); failure != "refused: The chat is gone." || !refusedFailure(failure) || reconnectFailure(failure) {
		t.Fatalf("unexpected permanent refusal formatting: %q", failure)
	}
	flood := sendFailure(&Later{Err: errors.New("Too many requests."), Until: time.Now().Add(30 * time.Second)})
	if !authority.IsFlood(flood) || authority.FloodWait(flood) < 28*time.Second || authority.FloodWait(flood) > 30*time.Second {
		t.Fatalf("unexpected flood failure formatting: %q", flood)
	}
	// Expired Later deadlines enforce a 1-second minimum wait.
	if over := sendFailure(&Later{Err: errors.New("Wait."), Until: time.Now().Add(-time.Minute)}); authority.FloodWait(over) != time.Second {
		t.Fatalf("expired Later flood wait = %q, want 1s", over)
	}
	if failure := sendFailure(ErrOffline); failure != reconnectOnly || !reconnectFailure(" SEND_PATH_DEGRADED ") || refusedFailure(failure) {
		t.Fatalf("unexpected offline failure formatting: %q", failure)
	}
	if failure := sendFailure(errors.New(" The server answered 502. ")); failure != "The server answered 502." {
		t.Fatalf("unexpected generic failure formatting: %q", failure)
	}
	if failure := sendFailure(errors.New(" ")); failure == "" {
		t.Fatal("blank error produced empty failure string")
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
		// Flood refusals honor the platform wait regardless of attempts.
		{flood, 2, at.Add(185 * time.Second), true},
		{"Flood control exceeded. Retry in 40 seconds", 0, at.Add(40 * time.Second), true},
		// Offline failures are due immediately on reconnect.
		{reconnectOnly, 1, at, true},
		// Permanent refusals are never retried by runtime timers.
		{"refused: Forbidden: bot was blocked by the user", 0, time.Time{}, false},
		// Other failures back off up to len(retryBackoff), leaving the last attempt for startup recovery.
		{"The server answered 502.", 0, at.Add(30 * time.Second), true},
		{"The server answered 502.", 1, at.Add(2 * time.Minute), true},
		{"The server answered 502.", 2, time.Time{}, false},
		{"The server answered 502.", 3, time.Time{}, false},
	}
	for _, c := range cases {
		if due, ok := retryAt(at, c.failure, c.attempts); ok != c.ok || !due.Equal(c.due) {
			t.Errorf("retryAt(%q, %d) = %v, %v, want %v, %v", c.failure, c.attempts, due, ok, c.due, c.ok)
		}
	}
	if retrySleep(-time.Minute) != retrySlack || retrySleep(time.Minute) != time.Minute+retrySlack ||
		retrySleep(48*time.Hour) != retrySleepMost+retrySlack {
		t.Fatal("retrySleep exceeded [retrySlack, retrySleepMost+retrySlack] bounds")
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
		// Ignored by nextRetry: reconnectOnly, permanent refusals, exhausted runtime retries, stale rows, and other platforms/profiles.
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
		t.Fatalf("nextRetry = %v, %v, want flood deadline", due, ok)
	}
	if due, ok := nextRetry(rows[2:7], "telegram", "default", now); ok {
		t.Fatalf("expected no due retry for sweep-only rows, got %v", due)
	}
	if due, ok := nextRetry(rows, "telegram", "bot", now); !ok || !due.Equal(now.Add(-time.Hour+time.Second)) {
		t.Fatalf("nextRetry(bot) = %v, %v", due, ok)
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
		t.Fatalf("unexpected failed rows: %+v", rows)
	}
	// Route advances r.Sent and stores partial progress so ledger handles retries without catch-up interference.
	sent, partly, behind := cursor(r)
	if sent != row || partly == nil || partly.Message != row || !behind.IsZero() {
		t.Fatalf("unexpected route state after failure: sent=%d, partly=%+v, behind=%v", sent, partly, behind)
	}
	if due, ok := nextRetry(rows, "testapp", "default", time.Now()); !ok || !due.Equal(rows[0].Updated.Add(30*time.Second)) {
		t.Fatalf("nextRetry = %v, %v", due, ok)
	}
	// Runtime sweep ignores obligations before their backoff deadline.
	conn.failing(1, nil)
	g.retry(g.ctx, link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("unexpected premature retry: %q", posted)
	}
	if again := owedFailed(t, deliveries); len(again) != 1 || again[0].Attempts != 0 {
		t.Fatalf("premature sweep modified attempts: %+v", again)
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
		t.Fatalf("unexpected offline failed rows: %+v", rows)
	}
	// Sweep skips claiming while disconnected so attempts are not consumed.
	g.retry(g.ctx, link)
	if rows := owedFailed(t, deliveries); len(rows) != 1 || rows[0].Attempts != 0 || rows[0].LastError != reconnectOnly {
		t.Fatalf("disconnected sweep modified rows: %+v", rows)
	}
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	g.retry(g.ctx, link)
	posted := conn.all()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationReconnectedMarker)) ||
		!strings.HasSuffix(posted[0], "You said hi") {
		t.Fatalf("unexpected reconnect delivery: %q", posted)
	}
	owedNone(t, deliveries)
	if _, partly, _ := cursor(r); partly != nil {
		t.Fatalf("partial progress not cleared: %+v", partly)
	}
	r.mu.Lock()
	replied := slices.Clone(r.Replied)
	r.mu.Unlock()
	if !slices.Contains(replied, replyPost{ID: "f1", Message: row}) {
		t.Fatalf("redelivered message not recorded in Replied: %+v", replied)
	}
}

func TestAnAnswerSentAgainGoesOnWhereItsPostStopped(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	// Platform limit forces splitting the message across multiple chunks.
	link.Platform.Limit = 120
	text := strings.Repeat("word ", 40)
	r, row := owedAnswer(t, g, link, "u1", text)
	conn.failing(2, errors.New("The server answered 502."))
	g.catchUp(g.ctx, link, r)
	first := conn.all()
	_, partly, _ := cursor(r)
	if len(first) != 1 || partly == nil || partly.Parts != 1 {
		t.Fatalf("partial post state: posted=%q, partly=%+v", first, partly)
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
	// Marker is posted separately ahead of the remaining unsent chunks.
	if len(posted) < 2 || posted[0] != "c-u1 "+strings.TrimSpace(authority.ObligationFloodMarker) || !strings.Contains(posted[1], "(2/") {
		t.Fatalf("unexpected resumed chunks: %q", posted)
	}
	owedNone(t, deliveries)
	if _, partly, _ := cursor(r); partly != nil {
		t.Fatalf("partial progress not cleared after completion: %+v", partly)
	}
}

func TestAnAnswerTheAppRefusedForGoodIsNotTriedAgain(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	conn.failing(1, Refuse(errors.New("Forbidden: bot was blocked by the user.")))
	g.catchUp(g.ctx, link, r)
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || !refusedFailure(rows[0].LastError) {
		t.Fatalf("unexpected permanent refusal rows: %+v", rows)
	}
	if due, ok := nextRetry(rows, "testapp", "default", time.Now()); ok {
		t.Fatalf("permanent refusal scheduled retry at %v", due)
	}
	if sent, partly, behind := cursor(r); sent != row || partly != nil || !behind.IsZero() {
		t.Fatalf("unexpected route state after refusal: sent=%d, partly=%+v, behind=%v", sent, partly, behind)
	}
	conn.failing(1, nil)
	g.retry(g.ctx, link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("permanent refusal retried unexpectedly: %q", posted)
	}
}

func TestAnAnswerTheRateLimitRefusedWaitsWhatTheAppAsked(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	conn.failing(1, &Later{Err: errors.New("Too many requests."), Until: time.Now().Add(time.Minute)})
	g.catchUp(g.ctx, link, r)
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || !authority.IsFlood(rows[0].LastError) {
		t.Fatalf("unexpected flood rows: %+v", rows)
	}
	due, ok := nextRetry(rows, "testapp", "default", time.Now())
	if !ok || due.Before(rows[0].Updated.Add(58*time.Second)) || due.After(rows[0].Updated.Add(time.Minute)) {
		t.Fatalf("flood retry due at %v, %v", due, ok)
	}
}

// Interrupted turns with a final answer in the transcript are settled and queued for startup delivery with the restart marker (upstream gateway/run_startup.py _ledger_crash_left_replies).
func TestAnAnswerCutOffByTheStopGoesOutWithTheRestartMarker(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, before := owedAnswer(t, g, link, "u1", "hi")
	turn, row := owedCut(t, g, link, r, "Cut turn reply")
	if kept := g.crashLeft(g.ctx, link, r); kept != row {
		t.Fatalf("crashLeft = %d, want %d", kept, row)
	}
	if status := owedTurn(t, g, link, turn.ID); status != authority.AdmissionTerminal {
		t.Fatalf("cut turn status = %s, want Terminal", status)
	}
	// A second pass is a no-op, and catch-up leaves the crash-left answer to the startup sweep.
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 || link.crashedAt(r) != row {
		t.Fatalf("second crashLeft = %d (crashedAt=%d), want 0 (%d)", kept, link.crashedAt(r), row)
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("catchUp posted %q, want only prior answer", posted)
	}
	if sent, _, _ := cursor(r); sent != row || before >= row {
		t.Fatalf("r.Sent = %d, want %d", sent, row)
	}
	g.swept(link)
	posted := conn.all()[1:]
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationRestartMarker)) ||
		!strings.HasSuffix(posted[0], "Cut turn reply") {
		t.Fatalf("startup sweep posted %q", posted)
	}
	owedNone(t, deliveries)
}

// Interrupted turns without a new answer leave prior answers to plain catch-up and stay unresolved for retry (upstream gateway/run_startup.py _crash_left_reply).
func TestAnAnswerBeforeTheCutTurnIsNotKeptAsOwed(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, row := owedAnswer(t, g, link, "u1", "hi")
	turn, ends := owedCut(t, g, link, r, "")
	if ends != row {
		t.Fatalf("last transcript row = %d, want %d", ends, row)
	}
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 {
		t.Fatalf("crashLeft = %d for pre-cut answer, want 0", kept)
	}
	if status := owedTurn(t, g, link, turn.ID); status != authority.AdmissionUnknown {
		t.Fatalf("cut turn without answer status = %s, want Unknown", status)
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("catchUp posted %q", posted)
	}
	owedNone(t, deliveries)

	// Already-delivered crash-left answers settle the turn without recording a duplicate obligation.
	other, _ := owedAnswer(t, g, link, "u2", "hey")
	sent, answer := owedCut(t, g, link, other, "Sent before the stop")
	g.catchUp(g.ctx, link, other)
	if kept := g.crashLeft(g.ctx, link, other); kept != 0 || owedTurn(t, g, link, sent.ID) != authority.AdmissionTerminal {
		t.Fatalf("already-sent crashLeft = %d or turn not settled", kept)
	}
	if at, _, _ := cursor(other); at != answer || !slices.Equal(conn.all()[1:], []string{"c-u2 You said hey", "c-u2 Sent before the stop"}) {
		t.Fatalf("route cursor = %d, posted = %q", at, conn.all())
	}
	owedNone(t, deliveries)

	// Routes with stale ResumePending and no unknown ledger turn do nothing.
	other.mu.Lock()
	other.ResumePending = time.Now()
	other.mu.Unlock()
	if kept := g.crashLeft(g.ctx, link, other); kept != 0 {
		t.Fatalf("crashLeft = %d after turn settled, want 0", kept)
	}
}

func TestAnAnswerOfAChatWhoseReplyWasNotCutOffIsSentPlainly(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	if kept := g.crashLeft(g.ctx, link, r); kept != 0 {
		t.Fatalf("crashLeft = %d for uninterrupted route, want 0", kept)
	}
	g.catchUp(g.ctx, link, r)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 You said hi" {
		t.Fatalf("unexpected posted messages: %q", posted)
	}
	owedNone(t, deliveries)
}

func TestABootClaimWhoseConnectionWentWaitsForTheReconnect(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	g.catchUp(g.ctx, link, r)
	_, row := owedCut(t, g, link, r, "Cut turn reply")
	if kept := g.crashLeft(g.ctx, link, r); kept != row {
		t.Fatalf("crashLeft = %d, want %d", kept, row)
	}
	conn.mu.Lock()
	conn.posted = nil
	conn.mu.Unlock()
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	g.swept(link)
	// Disconnected sweep releases the claim with reconnectOnly without consuming an attempt.
	rows := owedFailed(t, deliveries)
	if len(rows) != 1 || rows[0].Attempts != 0 || rows[0].LastError != reconnectOnly {
		t.Fatalf("unexpected failed rows after disconnected sweep: %+v", rows)
	}
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	g.swept(link)
	posted := conn.all()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c-u1 "+strings.TrimSpace(authority.ObligationReconnectedMarker)) {
		t.Fatalf("unexpected reconnect sweep delivery: %q", posted)
	}
	owedNone(t, deliveries)
}

func TestAPendingAnswerOfAStoppedProcessIsSentPlainly(t *testing.T) {
	g, link, conn, deliveries := owedHost(t)
	r, _ := owedAnswer(t, g, link, "u1", "hi")
	// Simulate another live process recording an obligation and then exiting.
	dir := link.Config.Dir()
	cfg := config.New(dir)
	other, err := processes.Join(dir, processes.Process{Purpose: processes.AsEmbedded})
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
	// Do not reclaim while the owning process is still running.
	g.swept(link)
	if posted := conn.all(); len(posted) != 0 {
		t.Fatalf("reclaimed obligation of running process: %q", posted)
	}
	other.Close()
	g.swept(link)
	if posted := conn.all(); len(posted) != 1 || posted[0] != "c-u1 Left by a stopped process" {
		t.Fatalf("unexpected recovered message: %q", posted)
	}
	owedNone(t, deliveries)
}
