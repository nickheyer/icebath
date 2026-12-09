package relay

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

func TestARunItsIcebathLeftIsJudgedCut(t *testing.T) {
	cutOff := runner.Reply{Stopped: true, Halt: runner.HaltCut, Failure: "The icebath that ran it ended before the run did."}
	for _, c := range []struct {
		name   string
		reply  runner.Reply
		began  bool
		cuts   int
		again  bool
		status string
	}{
		{"cut before its reply began waits again", cutOff, false, 0, true, ""},
		{"cut before its reply began time after time is refused", cutOff, false, mostCuts - 1, false, mail.Refused},
		{"cut once its reply began is not known", cutOff, true, 0, false, mail.Ambiguous},
		{"stopped as icebath stopped before its reply began waits again", runner.Reply{Stopped: true, Halt: runner.HaltShutdown}, false, 0,
			true, ""},
		{"stopped by a user is cancelled", runner.Reply{Stopped: true, Halt: runner.HaltAsked, Failure: "Stopped."}, true, 0, false,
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

// mailRelay sets up a relay over a store of the bots in a test folder, beside the session store chatRelay sets up, with the settings of the
// bots registered and a second profile, scout, whose bot the messages go to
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

// A message the bot of the profile default sends the bot of the profile scout from the session s1, where what came of it goes back
func message() mail.Mail {
	return mail.Mail{Target: "scout", Author: mail.Author{Kind: mail.FromBot, Profile: "default", Handle: mail.DefaultHandle, Name: "Planner",
		Session: "s1"}, Category: mail.Message, Message: "Check the build.", Text: "Check the build."}
}

// Admits the mail under a new id into the store of the relay as though it was sent the length of time given ago, its queue wait moved back
// with it, and gives the delivery as it stands then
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

// Takes the delivery up for this icebath whatever its place in line, as the relay takes one that waited past its queue wait or its
// lifetime, follows it as the relay does, and gives it as it stands once that ended
func taken(t *testing.T, r *Relay, id string) mail.Delivery {
	t.Helper()
	ctx := t.Context()
	d, ok, err := r.store.Adopt(ctx, id, r.process)
	if err != nil || !ok {
		t.Fatalf("the delivery %s was not taken up: %t, %v", id, ok, err)
	}
	newFollow(r, d).work(ctx)
	done, err := r.store.Delivery(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

// A message that waited past the lifetime of 15 minutes the profiles have by default, never given to its bot, is refused as expired with
// what kept it from its bot, and the bot that sent it hears that in the session it sent it from, as it hears of every refusal. One sent
// just now is not stale. One to a bot of a peer is refused before it is handed to the peer, by the lifetime of the profile that sent it:
// this relay knows no peers, so a hand-over would fail on it
func TestAStaleMessageIsRefusedAsExpired(t *testing.T) {
	r := mailRelay(t)
	ctx := t.Context()
	if got := r.lifetime("scout"); got != 15*time.Minute {
		t.Fatalf("the lifetime of a message by default is %s, want 15 minutes", got)
	}
	if fresh := sentAgo(t, r, message(), 0); r.stale(fresh, time.Now()) {
		t.Errorf("a message sent just now is taken as stale")
	}
	old := sentAgo(t, r, message(), time.Hour)
	if !r.stale(old, time.Now()) {
		t.Fatalf("a message sent an hour ago is not taken as stale: %+v", old)
	}
	done := taken(t, r, old.ID)
	if done.Status != mail.Refused || done.Reason != mail.Expired || done.Reply != "" || done.Silent || done.Ended.IsZero() {
		t.Fatalf("the stale message ended %s for %q, reply %q, ended at %s; want refused for %s with no reply", done.Status, done.Reason,
			done.Reply, done.Ended, mail.Expired)
	}
	for _, said := range []string{"The message for scout waited 1 hour to be taken up", "longer than the 15 minutes a message may wait",
		"so it was not delivered. It is safe to send it again."} {
		if !strings.Contains(done.Error, said) {
			t.Errorf("the refusal %q does not say %q", done.Error, said)
		}
	}
	answer, err := r.store.Delivery(ctx, mail.AnswerID(old.ID))
	if err != nil {
		t.Fatalf("no answer went back to the bot that sent the stale message: %v", err)
	}
	if done.Answered != answer.ID || answer.Category != mail.Answer || answer.Target != "default" || answer.Session != "s1" ||
		answer.Status != mail.Queued || !strings.Contains(answer.Message, "was not delivered: "+done.Error) {
		t.Errorf("the answer to the bot that sent the stale message: %+v, want one into the session s1 of default telling %q", answer,
			done.Error)
	}
	carried := message()
	carried.Target, carried.Peer, carried.Bot = "", "lab", "scout"
	far := taken(t, r, sentAgo(t, r, carried, time.Hour).ID)
	if far.Status != mail.Refused || far.Reason != mail.Expired || far.Run != "" ||
		!strings.Contains(far.Error, "The message for scout waited 1 hour to be taken up, longer than the 15 minutes") {
		t.Errorf("a stale message to a bot of a peer ended %s for %q, run %q: %q; want refused for %s before it was handed over",
			far.Status, far.Reason, far.Run, far.Error, mail.Expired)
	}
}

// What brings back what came of an earlier message never expires, however long it waited: an answer and a note. A message, the result of a
// run and its failure do. Nor is a delivery stale that was given to its bot, whose reply began or that ended
func TestAnAnswerNeverExpires(t *testing.T) {
	r := mailRelay(t)
	now := time.Now()
	for _, c := range []struct {
		category string
		expires  bool
	}{
		{mail.Message, true},
		{mail.Result, true},
		{mail.Failure, true},
		{mail.Answer, false},
		{mail.Note, false},
	} {
		d := mail.Delivery{Mail: mail.Mail{Target: "scout", Category: c.category}, Status: mail.Queued, Created: now.Add(-time.Hour)}
		if got := r.stale(d, now); got != c.expires {
			t.Errorf("a delivery of the kind %s an hour old is stale: %t, want %t", c.category, got, c.expires)
		}
	}
	for _, d := range []mail.Delivery{
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Queued, Run: "run-1", Created: now.Add(-time.Hour)},
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Running, Run: "run-1", Created: now.Add(-time.Hour)},
		{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Refused, Created: now.Add(-time.Hour)},
	} {
		if r.stale(d, now) {
			t.Errorf("a message an hour old that is %s with the run %q is taken as stale", d.Status, d.Run)
		}
	}
	answer := sentAgo(t, r, mail.Mail{Target: "default", Session: "s1", Author: mail.Author{Kind: mail.FromBot, Profile: "scout",
		Handle: "scout", Name: "scout"}, Category: mail.Answer, Message: "The build passed.", Text: "The build passed."}, 10*time.Hour)
	if r.stale(answer, time.Now()) {
		t.Errorf("an answer kept ten hours is taken as stale: %+v", answer)
	}
	if overdue := r.overdue(t.Context(), nil, time.Now()); len(overdue) != 0 {
		t.Errorf("the deliveries that waited past their lifetime: %+v, want none for an answer", overdue)
	}
}

// With the lifetime of a profile set empty its messages wait however long, as do those it sends to a bot of a peer once its own lifetime
// is empty, while every other profile keeps its own
func TestNoLifetimeNeverExpires(t *testing.T) {
	r := mailRelay(t)
	now := time.Now()
	old := mail.Delivery{Mail: mail.Mail{Target: "scout", Category: mail.Message}, Status: mail.Queued, Created: now.Add(-10 * time.Hour)}
	carried := mail.Delivery{Mail: mail.Mail{Peer: "lab", Bot: "scout", Author: mail.Author{Kind: mail.FromBot, Profile: "default"},
		Category: mail.Message}, Status: mail.Queued, Created: now.Add(-10 * time.Hour)}
	if !r.stale(old, now) || !r.stale(carried, now) {
		t.Fatalf("deliveries ten hours old are not stale under the lifetime the profiles have by default")
	}
	if err := r.config.In("scout").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.lifetime("scout"); got != 0 {
		t.Fatalf("the lifetime of scout set empty is %s, want none", got)
	}
	if r.stale(old, now) {
		t.Errorf("a message to scout ten hours old is stale with its lifetime empty")
	}
	if !r.stale(carried, now) {
		t.Errorf("a message default sent to a bot of a peer ten hours ago is not stale under the lifetime of default")
	}
	if err := r.config.In("default").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	if r.stale(carried, now) {
		t.Errorf("a message default sent to a bot of a peer ten hours ago is stale with the lifetime of default empty")
	}
}

// A lifetime a settings file edited by hand holds that is no length of time, or one under zero, which the setting does not take, reads as
// the lifetime of 15 minutes the setting has by default rather than as none, so such a file never lets messages wait forever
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
			t.Errorf("the lifetime read from %q is %s, want the default of 15 minutes", written, got)
		}
		if !r.stale(old, time.Now()) {
			t.Errorf("a message an hour old is not stale under the lifetime read from %q", written)
		}
	}
}

// A message that waited past both its queue wait and its lifetime is refused as expired, not as busy: the lifetime is judged first. With
// the lifetime empty the same message is refused for its queue wait
func TestTheLifetimeIsJudgedBeforeTheQueueWait(t *testing.T) {
	r := mailRelay(t)
	queued := message()
	queued.Wait = 2 * time.Minute
	both := sentAgo(t, r, queued, time.Hour)
	if both.Until.IsZero() || !time.Now().After(both.Until) {
		t.Fatalf("the queue wait of the message did not pass: until %s", both.Until)
	}
	if done := taken(t, r, both.ID); done.Status != mail.Refused || done.Reason != mail.Expired {
		t.Errorf("a message past its queue wait and its lifetime ended %s for %q: %q, want refused for %s", done.Status, done.Reason,
			done.Error, mail.Expired)
	}
	if err := r.config.In("scout").Set(botsconfig.EnvelopeTTL, ""); err != nil {
		t.Fatal(err)
	}
	busy := sentAgo(t, r, queued, time.Hour)
	if done := taken(t, r, busy.ID); done.Status != mail.Refused || done.Reason != mail.Busy ||
		!strings.Contains(done.Error, "was busy with other replies for 2 minutes") {
		t.Errorf("a message past its queue wait with no lifetime ended %s for %q: %q, want refused for %s", done.Status, done.Reason,
			done.Error, mail.Busy)
	}
}

// driving stands for the agent, which drives sessions: an icebath takes bot messages up only where something does. It is never asked to
// drive one here, as the message the test takes up ends before it reaches its bot
type driving struct{}

func (driving) Sources() []runner.Source                                 { return nil }
func (driving) Drive(context.Context, *runner.Run) (runner.Reply, error) { return runner.Reply{}, nil }
func (driving) Note(context.Context, string, string) error               { return nil }
func (driving) Idle(string) bool                                         { return true }

// A message stale behind the first of its line, which another icebath holds, is taken up and refused at once, though Due gives it only
// once it comes first or its queue wait passed and a person's message has none. The first is left to the icebath that holds it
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
		t.Fatalf("another icebath did not take up the first of the line: %t, %v", ok, err)
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.ID == late.ID {
			t.Fatalf("Due gives the message behind the first of its line, so this test shows nothing")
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
		t.Errorf("the stale message behind the first of its line: %s for %q, %v; want refused for %s", done.Status, done.Reason, err,
			mail.Expired)
	}
	first, err := r.store.Delivery(ctx, head.ID)
	if err != nil || first.Status != mail.Queued || first.Process != "elsewhere" {
		t.Errorf("the first of the line, which another icebath holds: %s held by %q, %v; want it left waiting to that icebath", first.Status,
			first.Process, err)
	}
}

// How long a message waited reads longer than its lifetime, in the largest units that make it so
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
			t.Errorf("a wait of %s beside a lifetime of %s reads %q, want %q", c.age, c.lifetime, got, c.want)
		}
	}
}
