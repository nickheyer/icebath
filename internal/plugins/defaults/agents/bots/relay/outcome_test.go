package relay

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

func TestARunItsIcebathLeftIsJudgedCut(t *testing.T) {
	cutOff := runner.Reply{Stopped: true, Halt: runner.HaltCut, Failure: "The owning icebath process exited before the run finished."}
	for _, c := range []struct {
		name   string
		reply  runner.Reply
		began  bool
		cuts   int
		again  bool
		status string
	}{
		{"cut before reply starts requeues", cutOff, false, 0, true, ""},
		{"repeatedly cut before reply starts is refused", cutOff, false, mostCuts - 1, false, mail.Refused},
		{"cut after reply starts is ambiguous", cutOff, true, 0, false, mail.Ambiguous},
		{"shutdown before reply starts requeues", runner.Reply{Stopped: true, Halt: runner.HaltShutdown}, false, 0,
			true, ""},
		{"stopped by user is cancelled", runner.Reply{Stopped: true, Halt: runner.HaltAsked, Failure: "Stopped."}, true, 0, false,
			mail.Cancelled},
		{"answered is settled", runner.Reply{Text: "Hello."}, true, 0, false, mail.Settled},
	} {
		f := newFollow(nil, mail.Delivery{ID: "d1", Cuts: c.cuts})
		ruled := f.judge(c.reply, c.began)
		if ruled.again != c.again || !c.again && ruled.end.Status != c.status {
			t.Errorf("%s: again %v, end %q, want again %v, end %q", c.name, ruled.again, ruled.end.Status, c.again, c.status)
		}
		if c.again && ruled.cut != (c.reply.Halt != runner.HaltAsked) {
			t.Errorf("%s: cut %v", c.name, ruled.cut)
		}
	}
}

// Sets up a relay with a bot mail store and a second profile, scout, in a temporary directory.
func mailRelay(t *testing.T) *Relay {
	t.Helper()
	base, _ := chatRelay(t)
	cfg := base.config
	botsconfig.Register(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("scout"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := mail.New(cfg, base.host)
	t.Cleanup(func() { store.Close() })
	return New(cfg, store, roster.New(cfg, nil, store), base.host, nil, base.stores, nil)
}

// Returns a test message from the default profile's bot to scout from session s1.
func message() mail.Mail {
	return mail.Mail{Target: "scout", Author: mail.Author{Kind: mail.FromBot, Profile: "default", Handle: mail.DefaultHandle, Name: "Planner",
		Session: "s1"}, Category: mail.Message, Message: "Check the build.", Text: "Check the build."}
}

// Inserts a mail item into the store backdated by ago, adjusting its queue wait deadline accordingly.
func sentAgo(t *testing.T, r *Relay, m mail.Mail, ago time.Duration) mail.Delivery {
	t.Helper()
	ctx := t.Context()
	m.ID = mail.NewID()
	if _, _, err := r.store.Admit(ctx, m, mail.Guard{}); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(r.store.Path(), "_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `UPDATE deliveries SET created_at = created_at - ?, wait_until = CASE WHEN wait_until > 0 THEN
		wait_until - ? ELSE 0 END WHERE id = ?`, ago.Milliseconds(), ago.Milliseconds(), m.ID); err != nil {
		t.Fatal(err)
	}
	d, err := r.store.Delivery(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Adopts a delivery, runs it through follow.work, and returns the updated delivery record.
func taken(t *testing.T, r *Relay, id string) mail.Delivery {
	t.Helper()
	ctx := t.Context()
	d, ok, err := r.store.Adopt(ctx, id, r.process())
	if err != nil || !ok {
		t.Fatalf("delivery %s was not adopted: %t, %v", id, ok, err)
	}
	newFollow(r, d).work(ctx)
	done, err := r.store.Delivery(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

// Verifies that expired local and peer messages are refused as expired and deliver a failure notice to the sender.
func TestAStaleMessageIsRefusedAsExpired(t *testing.T) {
	r := mailRelay(t)
	ctx := t.Context()
	if got := r.lifetime("scout"); got != 15*time.Minute {
		t.Fatalf("default message lifetime is %s, want 15m", got)
	}
	if fresh := sentAgo(t, r, message(), 0); r.stale(fresh, time.Now()) {
		t.Errorf("message sent just now marked as stale")
	}
	old := sentAgo(t, r, message(), time.Hour)
	if !r.stale(old, time.Now()) {
		t.Fatalf("message sent an hour ago not marked as stale: %+v", old)
	}
	done := taken(t, r, old.ID)
	if done.Status != mail.Refused || done.Reason != mail.Expired || done.Reply != "" || done.Silent || done.Ended.IsZero() {
		t.Fatalf("stale message ended %s (%q), reply %q, ended at %s; want refused (%s) with empty reply", done.Status, done.Reason,
			done.Reply, done.Ended, mail.Expired)
	}
	for _, want := range []string{"The message for scout waited 1 hour to be processed", "exceeding the 15 minutes maximum wait",
		"so it was not delivered. It is safe to send it again."} {
		if !strings.Contains(done.Error, want) {
			t.Errorf("refusal %q missing %q", done.Error, want)
		}
	}
	answer, err := r.store.Delivery(ctx, mail.AnswerID(old.ID))
	if err != nil {
		t.Fatalf("no answer sent back to stale message sender: %v", err)
	}
	if done.Answered != answer.ID || answer.Category != mail.Answer || answer.Target != "default" || answer.Session != "s1" ||
		answer.Status != mail.Queued || !strings.Contains(answer.Message, "was not delivered: "+done.Error) {
		t.Errorf("answer to sender: %+v, want queued answer in default session s1 with %q", answer,
			done.Error)
	}
	carried := message()
	carried.Target, carried.Peer, carried.Bot = "", "lab", "scout"
	far := taken(t, r, sentAgo(t, r, carried, time.Hour).ID)
	if far.Status != mail.Refused || far.Reason != mail.Expired || far.Run != "" ||
		!strings.Contains(far.Error, "The message for scout waited 1 hour to be processed, exceeding the 15 minutes") {
		t.Errorf("stale peer message ended %s (%q), run %q: %q; want refused (%s) before handoff",
			far.Status, far.Reason, far.Run, far.Error, mail.Expired)
	}
}

// Verifies that answers, notes, results, and failures never expire, while messages expire only while queued without a run.
func TestAnAnswerNeverExpires(t *testing.T) {
	r := mailRelay(t)
	now := time.Now()
	for _, c := range []struct {
		category string
		expires  bool
	}{
		{mail.Message, true},
		{mail.Result, false},
		{mail.Failure, false},
		{mail.Answer, false},
		{mail.Note, false},
	} {
		d := mail.Delivery{Mail: mail.Mail{Target: "scout", Category: c.category}, Status: mail.Queued, Created: now.Add(-time.Hour)}
		if got := r.stale(d, now); got != c.expires {
			t.Errorf("1h-old delivery of kind %s stale = %t, want %t", c.category, got, c.expires)
		}
	}
	for _, d := range []mail.Delivery{
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Queued, Run: "run-1", Created: now.Add(-time.Hour)},
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Running, Run: "run-1", Created: now.Add(-time.Hour)},
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Refused, Created: now.Add(-time.Hour)},
	} {
		if r.stale(d, now) {
			t.Errorf("1h-old %s message with run %q marked as stale", d.Status, d.Run)
		}
	}
	answer := sentAgo(t, r, mail.Mail{Target: "default", Session: "s1", Author: mail.Author{Kind: mail.FromBot, Profile: "scout",
		Handle: "scout", Name: "scout"}, Category: mail.Answer, Message: "The build passed.", Text: "The build passed."}, 10*time.Hour)
	if r.stale(answer, time.Now()) {
		t.Errorf("10h-old answer marked as stale: %+v", answer)
	}
	if overdue := r.overdue(t.Context(), nil, time.Now()); len(overdue) != 0 {
		t.Errorf("overdue deliveries: %+v, want empty for answer", overdue)
	}
}

// Verifies that clearing a profile's envelope TTL disables expiration for its deliveries without affecting other profiles.
func TestNoLifetimeNeverExpires(t *testing.T) {
	r := mailRelay(t)
	now := time.Now()
	old := mail.Delivery{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Queued, Created: now.Add(-10 * time.Hour)}
	carried := mail.Delivery{Mail: mail.Mail{Peer: "lab", Bot: "scout", Author: mail.Author{Kind: mail.FromBot, Profile: "default"},
		Category: mail.Message}, Status: mail.Queued, Created: now.Add(-10 * time.Hour)}
	if !r.stale(old, now) || !r.stale(carried, now) {
		t.Fatalf("10h-old deliveries should be stale under default lifetime")
	}
	if err := r.config.In("scout").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.lifetime("scout"); got != 0 {
		t.Fatalf("cleared scout lifetime = %s, want 0", got)
	}
	if r.stale(old, now) {
		t.Errorf("10h-old message to scout marked stale when scout lifetime is empty")
	}
	if !r.stale(carried, now) {
		t.Errorf("10h-old peer message from default not marked stale under default's lifetime")
	}
	if err := r.config.In("default").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	if r.stale(carried, now) {
		t.Errorf("10h-old peer message from default marked stale when default lifetime is empty")
	}
}

// Verifies that invalid or negative envelope_ttl config values fall back to the 15-minute default.
func TestAnUnreadableLifetimeIsTheDefault(t *testing.T) {
	r := mailRelay(t)
	old := mail.Delivery{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Queued, Created: time.Now().Add(-time.Hour)}
	file := filepath.Join(r.config.ProfileDir("scout"), "config.yaml")
	for _, written := range []string{"not-a-length", "-5m"} {
		if err := os.WriteFile(file, []byte("bots:\n  envelope_ttl: "+written+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := r.config.Load(); err != nil {
			t.Fatal(err)
		}
		if got := r.lifetime("scout"); got != 15*time.Minute {
			t.Errorf("lifetime for %q = %s, want 15m default", written, got)
		}
		if !r.stale(old, time.Now()) {
			t.Errorf("1h-old message not stale under fallback lifetime for %q", written)
		}
	}
}

// Verifies that expiration takes precedence over queue wait timeout when both have elapsed.
func TestTheLifetimeIsJudgedBeforeTheQueueWait(t *testing.T) {
	r := mailRelay(t)
	queued := message()
	queued.Wait = 2 * time.Minute
	both := sentAgo(t, r, queued, time.Hour)
	if both.Until.IsZero() || !time.Now().After(both.Until) {
		t.Fatalf("queue wait deadline did not pass: until %s", both.Until)
	}
	if done := taken(t, r, both.ID); done.Status != mail.Refused || done.Reason != mail.Expired {
		t.Errorf("expired and timed-out message ended %s (%q): %q, want refused (%s)", done.Status, done.Reason,
			done.Error, mail.Expired)
	}
	if err := r.config.In("scout").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	busy := sentAgo(t, r, queued, time.Hour)
	if done := taken(t, r, busy.ID); done.Status != mail.Refused || done.Reason != mail.Busy ||
		!strings.Contains(done.Error, "was busy with other replies for 2 minutes") {
		t.Errorf("timed-out message without lifetime ended %s (%q): %q, want refused (%s)", done.Status, done.Reason,
			done.Error, mail.Busy)
	}
}

// Stub runner driver; the test message expires before reaching the driver.
type driving struct{}

func (driving) Sources() []runner.Source                                 { return nil }
func (driving) Drive(context.Context, *runner.Run) (runner.Reply, error) { return runner.Reply{}, nil }
func (driving) Note(context.Context, string, string) error               { return nil }
func (driving) Idle(string) bool                                         { return true }

// Verifies that a stale message queued behind an active head delivery is still adopted and refused immediately.
func TestAStaleMessageIsTakenWhateverItsPlaceInLine(t *testing.T) {
	r := mailRelay(t)
	r.host.Register(driving{})
	ctx := t.Context()
	written := func(text string) mail.Mail {
		return mail.Mail{Target: "scout", Author: mail.Author{Kind: mail.FromPerson, Profile: "default", Name: "You"}, Category: mail.Message,
			Message: text, Text: text}
	}
	head := sentAgo(t, r, written("First."), time.Hour)
	late := sentAgo(t, r, written("Second."), time.Hour)
	if _, ok, err := r.store.Claim(ctx, head.ID, "elsewhere"); err != nil || !ok {
		t.Fatalf("failed to claim head delivery: %t, %v", ok, err)
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.ID == late.ID {
			t.Fatalf("Due returned queued message behind claimed head")
		}
	}
	r.pass(ctx)
	r.mu.Lock()
	f := r.following[late.ID]
	r.mu.Unlock()
	if f != nil {
		<-f.over
	}
	done, err := r.store.Delivery(ctx, late.ID)
	if err != nil || done.Status != mail.Refused || done.Reason != mail.Expired {
		t.Errorf("stale queued message: %s (%q), %v; want refused (%s)", done.Status, done.Reason, err,
			mail.Expired)
	}
	first, err := r.store.Delivery(ctx, head.ID)
	if err != nil || first.Status != mail.Queued || first.Process != "elsewhere" {
		t.Errorf("head delivery: %s owned by %q, %v; want queued owned by elsewhere", first.Status,
			first.Process, err)
	}
}

// Verifies that waited formats durations using only the largest units needed to exceed lifetime.
func TestTheWaitReadsLongerThanTheLifetime(t *testing.T) {
	for _, c := range []struct {
		age, lifetime time.Duration
		want          string
	}{
		{2*time.Hour + 5*time.Minute, 15 * time.Minute, "2 hours"},
		{3 * 24 * time.Hour, 15 * time.Minute, "3 days"},
		{15*time.Minute + 3*time.Second + 200*time.Millisecond, 15 * time.Minute, "15 minutes and 3 seconds"},
		{26*time.Hour + 30*time.Second, 25 * time.Hour, "1 day and 2 hours"},
		{time.Hour + 500*time.Millisecond, time.Hour, "1 hour and 500 milliseconds"},
		{time.Hour + 2*time.Minute + 4*time.Second, time.Hour + 2*time.Minute, "1 hour, 2 minutes and 4 seconds"},
	} {
		if got := waited(c.age, c.lifetime); got != c.want {
			t.Errorf("waited(%s, %s) = %q, want %q", c.age, c.lifetime, got, c.want)
		}
	}
}

// Verifies that lapseLinks measures a running relayed delivery from Started rather than Created.
func TestAClaimedRelayedMessageMeasuresWaitFromPickup(t *testing.T) {
	r := mailRelay(t)
	ctx := t.Context()
	if err := r.config.In("default").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	relayed := message()
	relayed.Target, relayed.Link, relayed.Bot = "", "office", "scout"
	queued := sentAgo(t, r, relayed, 2*time.Hour)

	carried, err := r.Drain(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(carried) != 1 || carried[0].ID != queued.ID || carried[0].Status != mail.Running || carried[0].Started.IsZero() {
		t.Fatalf("drained relayed delivery = %+v, want running delivery %s with Started set", carried, queued.ID)
	}
	claimed, err := r.store.Delivery(ctx, queued.ID)
	if err != nil {
		t.Fatal(err)
	}

	r.lapseLinks(ctx, claimed.Started.Add(5*time.Second))
	still, err := r.store.Delivery(ctx, queued.ID)
	if err != nil || still.Status != mail.Running {
		t.Fatalf("delivery 5s after pickup = %+v, err %v, want still running", still, err)
	}

	r.lapseLinks(ctx, claimed.Started.Add(linkWait+time.Second))
	lapsed, err := r.store.Delivery(ctx, queued.ID)
	if err != nil || lapsed.Status != mail.Ambiguous || lapsed.Reason != mail.Lapsed {
		t.Fatalf("delivery after linkWait from pickup = %+v, err %v, want ambiguous (%s)", lapsed, err, mail.Lapsed)
	}
}

// Verify that a client's report maps to refused, cancelled, ambiguous, or failed, and that only a transient provider failure is retried.
func TestRelayedReportsAndTransientFailuresMapToOutcomes(t *testing.T) {
	d := mail.Delivery{ID: "d1", Bot: "scout", Link: "c1"}
	for reason, want := range map[string]mail.End{
		mail.Busy:             {Status: mail.Refused, Reason: mail.Busy},
		"runtime_unavailable": {Status: mail.Refused, Reason: "runtime_unavailable"},
		"cancelled":           {Status: mail.Cancelled, Reason: mail.Stopped},
		mail.Lapsed:           {Status: mail.Ambiguous, Reason: mail.Lapsed},
		"disk_full":           {Status: mail.Failed, Reason: "disk_full"},
	} {
		if got := relayedEnd(d, "", "", reason); got.Status != want.Status || got.Reason != want.Reason {
			t.Errorf("relayedEnd(%q) = %s (%s), want %s (%s)", reason, got.Status, got.Reason, want.Status, want.Reason)
		}
	}
	for cause, again := range map[string]bool{"rate_limit": true, "context_overflow": true, "empty_response": true, "auth": false} {
		f := newFollow(nil, mail.Delivery{ID: "d1"})
		ruled := f.judge(runner.Reply{Failure: "The provider failed.", Cause: cause}, true)
		if ruled.again != again || !again && (ruled.end.Status != mail.Failed || ruled.end.Reason != cause) {
			t.Errorf("judge(%s) = again %v, end %s (%s), want again %v", cause, ruled.again, ruled.end.Status, ruled.end.Reason, again)
		}
	}
}
