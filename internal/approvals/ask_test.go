package approvals

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// gateRefused asserts that err is a tools.Refusal with the expected outcome and message substrings.
func gateRefused(t *testing.T, err error, outcome string, words ...string) *tools.Refusal {
	t.Helper()
	refusal, ok := err.(*tools.Refusal)
	if !ok || refusal == nil {
		t.Fatalf("expected refusal (%s), got %v", outcome, err)
	}
	if refusal.Outcome != outcome {
		t.Fatalf("refusal outcome = %q, want %q: %s", refusal.Outcome, outcome, refusal.Message)
	}
	for _, word := range words {
		if !strings.Contains(refusal.Message, word) {
			t.Fatalf("refusal message missing %q: %s", word, refusal.Message)
		}
	}
	return refusal
}

// Verifies Canonical normalization and chosen choice-clamping behavior.
func TestAnswersAreReadInTheVocabularyOfThePrompts(t *testing.T) {
	for given, want := range map[any]string{" APPROVE ": Once, "Approved": Once, "allow": Once, "ALWAYS": Always, "Session ": Session,
		"deny": Deny, "maybe": "maybe", 42: "", nil: ""} {
		if got := Canonical(given); got != want {
			t.Fatalf("Canonical(%v) = %q, want %q", given, got, want)
		}
	}
	if Canonical([]string{Once}) != "" {
		t.Fatal("slice input returned non-empty Canonical value")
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
			t.Fatalf("chosen(%v, %q) = %q, want %q", c.offered, c.answer, got, c.counts)
		}
	}
}

// Verify that "approve" aliases grant Once, while unrecognized answers refuse without logging a user denial.
func TestAnApprovePressAnswersOnceAndAnUnknownAnswerRefuses(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "edit the files that steer agents", Target: "AGENTS.md", Strict: true}
	a, cfg := gateProfile(t, "")
	c := Context{Session: "s", Config: cfg}
	for _, press := range []string{"APPROVE", " approved", "Allow"} {
		shown := answerWith(a, "s", press)
		if err := a.Gate(ctx, c, gate); err != nil {
			t.Fatalf("Gate with %q failed: %v", press, err)
		}
		if len(*shown) != 1 || !slices.Equal(choiceValues((*shown)[0].Choices), []string{Once, Deny}) {
			t.Fatalf("unexpected prompt choices: %+v", *shown)
		}
	}
	for _, answer := range []string{"maybe", "", "yes please"} {
		answerWith(a, "s", answer)
		refusal := gateRefused(t, a.Gate(ctx, c, gate), "unrecognized_answer", "not a recognized decision", "NO consent")
		if strings.Contains(refusal.Message, "denied by user") || refusal.Summary != "This action did not run." {
			t.Fatalf("unrecognized answer %q treated as user denial: %+v", answer, refusal)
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

// Verify background child prompt routing across parent-session clients for once, deny, timeout, lease release, and missing display channel.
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
					t.Fatalf("Gate failed after Once: %v", err)
				}
				return
			}
			expected := want.(*tools.Refusal)
			gateRefused(t, err, expected.Outcome, expected.Message)
			if a.Blocked() != 0 {
				t.Fatalf("Blocked() = %d, want 0", a.Blocked())
			}
		})
	}
}

// Verify that Release revokes active child leases and that unwatched child prompts fail as undelivered.
func TestAClearedSessionRevokesItsLeases(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	a, cfg := gateProfile(t, "")
	l := a.Acquire("parent")
	child := Context{Session: "parent", Config: cfg, Source: "telegram", Lease: l}
	a.Watch("parent", func() { a.Release(ctx, "parent") })
	gateRefused(t, a.Gate(ctx, child, gate), "cancelled", "the session ended before the prompt was answered")
	if l.deliverable() != true || len(a.leases) != 0 {
		t.Fatalf("lease still tracked after Release: %v", a.leases)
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
	if refusal.Summary != "Could not deliver the approval prompt, so the action did not run." || !slices.Equal(settled, []string{SettledUndelivered}) {
		t.Fatalf("undelivered refusal=%+v, settled=%v", refusal, settled)
	}
}

// Verify that prompts only coalesce when they share the same lease owner and authorized approvers.
func TestPromptsOfDifferentOwnersOrAnswerersNeverCoalesce(t *testing.T) {
	ctx := context.Background()
	gate := tools.Gate{Key: "risky", Target: "deploy"}
	a, cfg := gateProfile(t, "approvals:\n  approvers:\n    - ops\n")
	first, second := a.Acquire("parent"), a.Acquire("parent")
	defer first.Release()
	defer second.Release()
	// Enqueues an already-expired prompt so coalesced callers immediately time out.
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
		t.Fatalf("second child's prompt failed: %v", err)
	}
	if len(*shown) != 2 {
		t.Fatalf("expected 2 separate prompts, got %v", *shown)
	}

	leading(second, Asker{})
	shown = answerWith(a, "parent", Once)
	gateRefused(t, a.Gate(ctx, Context{Session: "parent", Config: cfg, Lease: second}, gate), "timeout")
	if len(*shown) != 0 {
		t.Fatalf("expected coalescing onto same child prompt, got %v", *shown)
	}

	leading(nil, Asker{ID: "alice"})
	shown = answerWith(a, "parent", Once)
	if err := a.Gate(ctx, Context{Session: "parent", Config: cfg, Asker: Asker{ID: "bob"}}, gate); err != nil || len(*shown) != 2 {
		t.Fatalf("different asker prompt coalesced unexpectedly (%v): %v", *shown, err)
	}
	leading(nil, Asker{ID: "alice"})
	shown = answerWith(a, "parent", Once)
	gateRefused(t, a.Gate(ctx, Context{Session: "parent", Config: cfg, Asker: Asker{ID: "alice"}}, gate), "timeout")
	if len(*shown) != 0 {
		t.Fatalf("same asker prompt did not coalesce: %v", *shown)
	}
}

// Verifies that ResolveCard enforces prompt ID matching, deny-only restrictions, and authorization callbacks.
func TestACardAnswersOnlyItsOwnPromptAsAllowed(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	p := waitingIn(a, "s", "rm -rf build")
	q := waitingIn(a, "s", "git push --force")
	a.mu.Lock()
	p.denyOnly, q.denyOnly, p.Choices, q.Choices = true, true, choices(false, false), choices(false, false)
	p.authority = Authority{RequesterID: "u1", Approvers: []string{"*"}}
	a.mu.Unlock()
	if a.ResolveCard("s", Answer{Choice: Deny}, nil) != 0 {
		t.Fatal("card without prompt ID resolved a prompt")
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve"}, nil) != 0 {
		t.Fatal("approve bypassed denyOnly restriction")
	}
	a.Restrict("s", p.ID, false)
	var asked []Authority
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve"}, func(who Authority) bool { asked = append(asked, who); return false }) != 0 {
		t.Fatal("unauthorized callback resolved prompt")
	}
	if len(asked) != 1 || asked[0].RequesterID != "u1" {
		t.Fatalf("authority callback received %+v", asked)
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: "approve", By: "u1"}, func(Authority) bool { return true }) != 1 || p.choice != Once || p.by != "u1" {
		t.Fatalf("authorized approve gave choice=%q", p.choice)
	}
	if a.ResolveCard("s", Answer{ID: p.ID, Choice: Deny}, nil) != 0 {
		t.Fatal("card resolved an already-settled prompt")
	}
	if a.ResolveCard("s", Answer{ID: q.ID, Choice: " DENY"}, nil) != 1 || q.choice != Deny {
		t.Fatalf("deny on denyOnly card gave choice=%q", q.choice)
	}
}

func TestAnswersAndObserversStayInTheSessionWhileChildTransportsFollowTheirLease(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	lease := a.Acquire("parent")
	defer lease.Release()
	p := waitingIn(a, "parent", "child")
	p.owner, p.Choices = lease, choices(false, false)
	waitingIn(a, "other", "other-prompt")
	answer := Answer{ID: p.ID, Choice: Once}
	if a.ObserveSettle("other", p.ID, func(string) {}) || a.Resolve("other", answer) != 0 || a.ResolveCard("other", answer, nil) != 0 {
		t.Fatal("another session could observe or resolve this prompt")
	}
	a.Continue("parent", "next", "continued")
	if a.Resolve("parent", answer) != 0 || a.resolve("parent", lease, answer, nil) != 1 || p.choice != Once {
		t.Fatal("only the child lease should follow the prompt from its previous session")
	}
	var reason string
	observe := func(why string) { reason = why }
	if a.ObserveSettle("other", p.ID, observe) || !a.ObserveSettle("next", p.ID, observe) || reason != SettledResolved {
		t.Fatal("late settlement escaped its session or failed to follow the lease")
	}
}

// Verifies Blocked, Authorities, Ack, and Withdraw on the chat queue.
func TestTheQueueVerbsOfAChat(t *testing.T) {
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	p := waitingIn(a, "s", "rm -rf build")
	waitingIn(a, "s", "git push --force")
	waitingIn(a, "t", "reboot")
	a.mu.Lock()
	p.authority = Authority{RequesterID: "u1", Approvers: []string{"ops"}, ApproversOnly: true}
	a.mu.Unlock()
	if a.Blocked() != 3 {
		t.Fatalf("Blocked() = %d, want 3", a.Blocked())
	}
	authorities := a.Authorities("s")
	if len(authorities) != 2 || authorities[p.ID].RequesterID != "u1" || !authorities[p.ID].ApproversOnly {
		t.Fatalf("Authorities = %+v", authorities)
	}
	authorities[p.ID].Approvers[0] = "changed"
	if a.Authorities("s")[p.ID].Approvers[0] != "ops" {
		t.Fatal("Authorities returned mutable internal slice")
	}
	if !a.Ack("s", p.ID) || a.Ack("s", "gone") {
		t.Fatal("Ack returned unexpected result")
	}
	if !a.Withdraw("s", p.ID, "the only window cannot show it") || a.Withdraw("s", p.ID, "again") {
		t.Fatal("Withdraw returned unexpected result")
	}
	withdrawn(t, p, "the only window cannot show it")
	var late string
	if a.Ack("s", p.ID) || a.Blocked() != 2 || a.Settle("s", p.ID, func(string) {}) ||
		!a.ObserveSettle("s", p.ID, func(reason string) { late = reason }) || late != SettledClosed || a.ObserveSettle("s", "gone", func(string) {}) {
		t.Fatal("withdrawn prompt still active in queue")
	}
}

// Verifies that Settle and ObserveSettle hooks execute once per prompt regardless of resolution path or panics.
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
						t.Error("Settle failed on pending prompt")
					}
					a.ObserveSettle("s", p.ID, func(reason string) { observed = append(observed, reason) })
					c.end(a, p.ID)
				}
			})
			err := a.Gate(ctx, Context{Session: "s", Config: cfg}, gate)
			if c.outcome == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.outcome != "" {
				gateRefused(t, err, c.outcome)
			}
			if !slices.Equal(settled, []string{c.reason}) || !slices.Equal(observed, []string{c.reason}) {
				t.Fatalf("settled=%v observed=%v, want [%s]", settled, observed, c.reason)
			}
		})
	}
}
