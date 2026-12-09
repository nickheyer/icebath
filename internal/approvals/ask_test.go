package approvals

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The refusal a gate gave, failing when it let the action go ahead or refused it otherwise
func gateRefused(t *testing.T, err error, outcome string, words ...string) *tools.Refusal {
	t.Helper()
	refusal, ok := err.(*tools.Refusal)
	if !ok || refusal == nil {
		t.Fatalf("the action went ahead (%v), want it refused as %s", err, outcome)
	}
	if refusal.Outcome != outcome {
		t.Fatalf("the refusal is %q, want %q: %s", refusal.Outcome, outcome, refusal.Message)
	}
	for _, word := range words {
		if !strings.Contains(refusal.Message, word) {
			t.Fatalf("the refusal does not say %q: %s", word, refusal.Message)
		}
	}
	return refusal
}

// Answers are read in the vocabulary of the prompts: case and spacing dropped, an affirmative word read as once, anything that is no text
// read as nothing
func TestAnswersAreReadInTheVocabularyOfThePrompts(t *testing.T) {
	for given, want := range map[any]string{" APPROVE ": Once, "Approved": Once, "allow": Once, "ALWAYS": Always, "Session ": Session,
		"deny": Deny, "maybe": "maybe", 42: "", nil: ""} {
		if got := Canonical(given); got != want {
			t.Fatalf("%v reads as %q, want %q", given, got, want)
		}
	}
	if Canonical([]string{Once}) != "" {
		t.Fatal("a list reads as an answer")
	}
	once, lasting := choices(false, false), choices(true, true)
	for _, c := range []struct {
		offered        []Choice
		answer, counts string
	}{
		{once, Always, Once}, {once, Session, Once}, {once, Once, Once}, {once, Deny, Deny}, {once, "maybe", unrecognized},
		{once, "", unrecognized}, {lasting, Always, Always}, {lasting, Session, Session},
	} {
		if got := chosen(c.offered, c.answer); got != c.counts {
			t.Fatalf("%q to a prompt offering %v counts as %q, want %q", c.answer, c.offered, got, c.counts)
		}
	}
}

// An Approve press on a prompt that offers one run answers that run; an answer that is neither consent nor deny refuses as no consent,
// never as the user's deny
func TestAnApprovePressAnswersOnceAndAnUnknownAnswerRefuses(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "edit the files that steer agents", Target: "AGENTS.md", Strict: true}
	a, cfg := gateProfile(t, "")
	c := Context{Session: "s", Config: cfg}
	for _, press := range []string{"APPROVE", " approved", "Allow"} {
		shown := answerWith(a, "s", press)
		if err := a.Gate(ctx, c, gate); err != nil {
			t.Fatalf("%q did not let the action through: %v", press, err)
		}
		if len(*shown) != 1 || !slices.Equal(choiceValues((*shown)[0].Choices), []string{Once, Deny}) {
			t.Fatalf("the prompt shown was %+v", *shown)
		}
	}
	for _, answer := range []string{"maybe", "", "yes please"} {
		answerWith(a, "s", answer)
		refusal := gateRefused(t, a.Gate(ctx, c, gate), "unrecognized_answer", "not a recognized decision", "NO consent")
		if strings.Contains(refusal.Message, "denied by user") || refusal.Summary != "This action did not run." {
			t.Fatalf("an unknown answer %q reads as the user's deny: %+v", answer, refusal)
		}
	}
	answerWith(a, "s", " DENY ")
	gateRefused(t, a.Gate(ctx, c, gate), "denied", "denied by user")
}

func choiceValues(offered []Choice) []string {
	var out []string
	for _, c := range offered {
		out = append(out, c.Value)
	}
	return out
}

// A background child's prompt reaches the windows and chats of the session it came from after the turn that dispatched it ended, and the
// answer there applies to it: once runs it, deny refuses it, silence times out, the child ending withdraws it, and with nothing showing the
// session it is refused at once as undelivered
func TestAChildsPromptAfterItsParentEnded(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	cases := map[string]func(t *testing.T, a *Approvals, l *Lease) error{
		"once": func(t *testing.T, a *Approvals, l *Lease) error {
			answerWith(a, "parent", Once)
			return nil
		},
		"deny": func(t *testing.T, a *Approvals, l *Lease) error {
			answerWith(a, "parent", Deny)
			return &tools.Refusal{Outcome: "denied"}
		},
		"timeout": func(t *testing.T, a *Approvals, l *Lease) error {
			a.Watch("parent", func() {})
			return &tools.Refusal{Outcome: "timeout"}
		},
		"cancel": func(t *testing.T, a *Approvals, l *Lease) error {
			a.Watch("parent", func() { l.Release() })
			return &tools.Refusal{Outcome: "cancelled", Message: "background task ended"}
		},
		"missing": func(t *testing.T, a *Approvals, l *Lease) error {
			return &tools.Refusal{Outcome: "notify_failed", Message: "no approval channel is available"}
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			a, cfg := gateProfile(t, "approvals:\n  timeout: 0\n")
			l := a.Acquire("parent")
			defer l.Release()
			want := prepare(t, a, l)
			err := a.Gate(ctx, Context{Session: "parent", Config: cfg, Source: "telegram", Lease: l}, gate)
			if want == nil {
				if err != nil {
					t.Fatalf("the answer once did not let the child's action through: %v", err)
				}
				return
			}
			expected := want.(*tools.Refusal)
			gateRefused(t, err, expected.Outcome, expected.Message)
			if a.Blocked() != 0 {
				t.Fatalf("%d prompts still wait", a.Blocked())
			}
		})
	}
}

// Letting go of a session revokes the leases its children hold: a prompt waiting is withdrawn as the session ending, and the children's
// later prompts are withdrawn at once. A child whose session stops being shown while it runs is refused as undelivered
func TestAClearedSessionRevokesItsLeases(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	a, cfg := gateProfile(t, "")
	l := a.Acquire("parent")
	child := Context{Session: "parent", Config: cfg, Source: "telegram", Lease: l}
	a.Watch("parent", func() { a.Release(ctx, "parent") })
	gateRefused(t, a.Gate(ctx, child, gate), "cancelled", "the session ended before the prompt was answered")
	if l.deliverable() != true || len(a.leases) != 0 {
		t.Fatalf("the lease is still held: %v", a.leases)
	}
	a.Watch("parent", func() {})
	gateRefused(t, a.Gate(ctx, child, gate), "notify_failed", "no approval channel is available")

	a, cfg = gateProfile(t, "")
	l = a.Acquire("parent")
	defer l.Release()
	var settled []string
	a.Watch("parent", func() {
		for _, p := range a.Pending("parent") {
			a.Settle("parent", p.ID, func(reason string) { settled = append(settled, reason) })
			a.Unwatch("parent", "the session was released before the prompt was answered")
		}
	})
	refusal := gateRefused(t, a.Gate(ctx, Context{Session: "parent", Config: cfg, Source: "telegram", Lease: l}, gate), "notify_failed",
		"no approval channel is available")
	if refusal.Summary != "The question could not reach you, so the action did not run." || !slices.Equal(settled, []string{SettledUndelivered}) {
		t.Fatalf("the undelivered prompt ended as %+v, settled %v", refusal, settled)
	}
}

// A prompt waits on an identical one already asked only when both are the same child's, or the session's own, and the same people may
// answer both: two children never share one answer, nor two people one approver list
func TestPromptsOfDifferentOwnersOrAnswerersNeverCoalesce(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	a, cfg := gateProfile(t, "approvals:\n  approvers:\n    - ops\n")
	first, second := a.Acquire("parent"), a.Acquire("parent")
	defer first.Release()
	defer second.Release()
	// A prompt already waiting, as decide raises it for the gate, past its deadline so one that waits on it times out at once
	leading := func(owner *Lease, asker Asker) {
		c := Context{Session: "parent", Config: cfg, Lease: owner, Asker: asker}
		p := &prompt{Prompt: Prompt{ID: "leader", Command: display(cfg, gate.Target), Keys: []string{gate.Key}, identity: gate.Target,
			Deadline: time.Now().Add(-time.Second)}, done: make(chan struct{}), owner: owner, authority: c.Authority(), denyOnly: true}
		a.mu.Lock()
		s := a.session("parent")
		s.queue = []*prompt{p}
		a.mu.Unlock()
	}

	leading(first, Asker{})
	shown := answerWith(a, "parent", Once)
	if err := a.Gate(ctx, Context{Session: "parent", Config: cfg, Lease: second}, gate); err != nil {
		t.Fatalf("the second child's prompt was not asked on its own: %v", err)
	}
	if len(*shown) != 2 {
		t.Fatalf("the prompts answered were %v", *shown)
	}

	leading(second, Asker{})
	shown = answerWith(a, "parent", Once)
	gateRefused(t, a.Gate(ctx, Context{Session: "parent", Config: cfg, Lease: second}, gate), "timeout")
	if len(*shown) != 0 {
		t.Fatalf("a prompt of the same child was asked again: %v", *shown)
	}

	leading(nil, Asker{ID: "alice"})
	shown = answerWith(a, "parent", Once)
	if err := a.Gate(ctx, Context{Session: "parent", Config: cfg, Asker: Asker{ID: "bob"}}, gate); err != nil || len(*shown) != 2 {
		t.Fatalf("another asker's prompt waited on alice's (%v): %v", *shown, err)
	}
	leading(nil, Asker{ID: "alice"})
	shown = answerWith(a, "parent", Once)
	gateRefused(t, a.Gate(ctx, Context{Session: "parent", Config: cfg, Asker: Asker{ID: "alice"}}, gate), "timeout")
	if len(*shown) != 0 {
		t.Fatalf("alice's identical prompt was asked again: %v", *shown)
	}
}

// A card answers only the prompt it was drawn for: none without its id or once that prompt settled, only deny until the chat lifts the
// restriction, and only for one the may check lets answer, which reads who may answer that prompt
func TestACardAnswersOnlyItsOwnPromptAsAllowed(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	p := waitingIn(a, "s", "rm -rf build")
	q := waitingIn(a, "s", "git push --force")
	a.mu.Lock()
	p.denyOnly, q.denyOnly, p.Choices, q.Choices = true, true, choices(false, false), choices(false, false)
	p.authority = Authority{RequesterID: "u1", Approvers: []string{"*"}}
	a.mu.Unlock()
	if a.ResolveCard("s", Answer{Choice: Deny}, nil) != 0 {
		t.Fatal("a card without a prompt id answered one")
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve"}, nil) != 0 {
		t.Fatal("an approve press answered a prompt whose card may only deny it")
	}
	a.Restrict("s", p.ID, false)
	var asked []Authority
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve"}, func(who Authority) bool { asked = append(asked, who); return false }) != 0 {
		t.Fatal("a press the may check refused answered the prompt")
	}
	if len(asked) != 1 || asked[0].RequesterID != "u1" {
		t.Fatalf("the may check read %+v", asked)
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve", By: "u1"}, func(Authority) bool { return true }) != 1 || p.choice != Once || p.by != "u1" {
		t.Fatalf("an allowed approve press answered %q", p.choice)
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: Deny}, nil) != 0 {
		t.Fatal("a card answered a prompt that already settled")
	}
	if a.ResolveCard("s", Answer{ID: q.ID, Choice: " DENY"}, nil) != 1 || q.choice != Deny {
		t.Fatalf("a deny press on a deny-only card answered %q", q.choice)
	}
}

// The verbs a chat drives a prompt with: withdraw, ack, who may answer each, and how many wait in every session
func TestTheQueueVerbsOfAChat(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	p := waitingIn(a, "s", "rm -rf build")
	waitingIn(a, "s", "git push --force")
	waitingIn(a, "t", "reboot")
	a.mu.Lock()
	p.authority = Authority{RequesterID: "u1", Approvers: []string{"ops"}, ApproversOnly: true}
	a.mu.Unlock()
	if a.Blocked() != 3 {
		t.Fatalf("%d prompts wait", a.Blocked())
	}
	authorities := a.Authorities("s")
	if len(authorities) != 2 || authorities[p.ID].RequesterID != "u1" || !authorities[p.ID].ApproversOnly {
		t.Fatalf("who may answer reads %+v", authorities)
	}
	authorities[p.ID].Approvers[0] = "changed"
	if a.Authorities("s")[p.ID].Approvers[0] != "ops" {
		t.Fatal("the listing hands out the prompt's own approvers")
	}
	if !a.Ack("s", p.ID) || a.Ack("s", "gone") {
		t.Fatal("ack does not say whether the prompt waits")
	}
	if !a.Withdraw("s", p.ID, "the only window cannot show it") || a.Withdraw("s", p.ID, "again") {
		t.Fatal("withdraw does not answer whether the prompt waited")
	}
	withdrawn(t, p, "the only window cannot show it")
	if a.Ack("s", p.ID) || a.Blocked() != 2 || a.Settle("s", p.ID, func(string) {}) || a.ObserveSettle("s", p.ID, func(string) {}) {
		t.Fatal("a withdrawn prompt is still held")
	}
}

// The settle hooks of a prompt run once whatever ends its wait, told why: an answer, a withdrawal, the deadline. A hook that fails stops
// none of the others
func TestSettleHooksRunOnceWithWhyTheWaitEnded(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	for _, c := range []struct {
		name, text, reason, outcome string
		end                         func(a *Approvals, id string)
	}{
		{"answered", "", SettledResolved, "", func(a *Approvals, id string) { a.Resolve("s", Answer{ID: id, Choice: Once}) }},
		{"withdrawn", "", SettledClosed, "cancelled", func(a *Approvals, id string) { a.Withdraw("s", id, "the window closed") }},
		{"timeout", "approvals:\n  timeout: 0\n", SettledTimeout, "timeout", func(*Approvals, string) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, cfg := gateProfile(t, c.text)
			var settled, observed []string
			a.Watch("s", func() {
				for _, p := range a.Pending("s") {
					if !a.Settle("s", p.ID, func(reason string) { settled = append(settled, reason); panic("the surface failed") }) {
						t.Error("a waiting prompt took no settle hook")
					}
					a.ObserveSettle("s", p.ID, func(reason string) { observed = append(observed, reason) })
					c.end(a, p.ID)
				}
			})
			err := a.Gate(ctx, Context{Session: "s", Config: cfg}, gate)
			if c.outcome == "" && err != nil {
				t.Fatalf("the answered prompt refused: %v", err)
			}
			if c.outcome != "" {
				gateRefused(t, err, c.outcome)
			}
			if !slices.Equal(settled, []string{c.reason}) || !slices.Equal(observed, []string{c.reason}) {
				t.Fatalf("the hooks heard %v and %v, want %s once each", settled, observed, c.reason)
			}
		})
	}
}
