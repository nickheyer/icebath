package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// salvageEngine is the rig's engine that can shrink a compaction that came out larger than what it replaces: it answers each ask with the
// messages given and keeps the budget it was asked to shrink under
type salvageEngine struct {
	*occupancyEngine
	out     []*sessionsv1.Message
	mu      sync.Mutex
	budgets []int
}

func (e *salvageEngine) Salvage(_, _ []*sessionsv1.Message, budget int) []*sessionsv1.Message {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.budgets = append(e.budgets, budget)
	return e.out
}

// asked returns the budgets the engine was asked to shrink under
func (e *salvageEngine) asked() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]int(nil), e.budgets...)
}

// guardReply is the newest reply of the transcript guardRig stores, which the user was shown last
var guardReply = strings.Repeat("The second dashboard shows the queue draining after the restart. ", 6)

// guardRig returns the occupancy rig whose session stores two questions, each with two pictures, and their replies, its turn bound on the
// route once the route learned the price given, none for 0. It returns the rough size of the stored messages at the default price and at
// the price learned, and the session's history
func guardRig(t *testing.T, learned int) (*occupancyRig, []*sessionsv1.Message) {
	t.Helper()
	o := newOccupancyRig(t)
	stored := []*sessionsv1.Message{
		shown(sessionsv1.Role_ROLE_USER, "What do these two dashboards show?", 2),
		shown(sessionsv1.Role_ROLE_ASSISTANT, strings.Repeat("The first dashboard shows the outage starting at noon. ", 6), 0),
		shown(sessionsv1.Role_ROLE_USER, "And these two from after the restart?", 2),
		shown(sessionsv1.Role_ROLE_ASSISTANT, guardReply, 0),
	}
	if err := o.store.Append(t.Context(), o.id, stored...); err != nil {
		t.Fatal(err)
	}
	if learned > 0 {
		if got := o.learn(t, learned); got != learned {
			t.Fatalf("the first observation of %d tokens an image was learned as %d", learned, got)
		}
	}
	o.step(t)
	return o, o.history(t)
}

// paddedSummary returns a summary message of the user whose rough size with the messages after it, priced at the image price, is the
// target, or as near above it as the summary's label allows
func paddedSummary(target, image int, after ...*sessionsv1.Message) *sessionsv1.Message {
	label := "Summary of the dashboards so far: "
	base := contexts.Estimate(append([]*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, label, 0)}, after...), image, nil)
	return shown(sessionsv1.Role_ROLE_USER, label+strings.Repeat("x", 4*max(target-base, 0)), 0)
}

// compressBeside runs a compaction of the rig's session beside its work on the engine given, and returns how it came out
func (o *occupancyRig) compressBeside(t *testing.T, engine contexts.Engine) compressed {
	t.Helper()
	env := o.step(t)
	out, err := o.a.compress(t.Context(), o.r, o.settings, env, engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute,
		ceiling: time.Minute})
	if err != nil {
		t.Fatalf("the compaction returned %v", err)
	}
	return out
}

// lastOutcome returns how the engine was told the newest compaction was settled
func lastOutcome(t *testing.T, e *scriptedEngine) contexts.Outcome {
	t.Helper()
	outcomes := e.outcomes()
	if len(outcomes) == 0 {
		t.Fatal("the engine was never told how the compaction was settled")
	}
	return outcomes[len(outcomes)-1]
}

// A compaction that drops the pictures and adds text is weighed against the transcript at the price an image costs on the route as its
// provider's usage taught: stored where each picture costs more than the default though at the default it would grow, and refused as
// would_grow where each costs less though at the default it would shrink. The size it is settled with carries that one price (owner's
// item 4: the would-grow guard priced with the learned price; upstream image_token_cost read by every estimate of the compression, and the
// would-grow refusal of compress_context, agent/conversation_compression.py)
func TestTheWouldGrowGuardWeighsPicturesAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		// The summary is sized half way between the transcript's size at these two prices
		low, high int
		stored    bool
	}{
		{name: "dearer pictures learned", learned: 4000, low: provider.ImageTokens, high: 4000, stored: true},
		{name: "the same summary at the default price", low: provider.ImageTokens, high: 4000},
		{name: "cheaper pictures learned", learned: 500, low: 500, high: provider.ImageTokens},
		{name: "the same summary at the default price, shrinking", low: 500, high: provider.ImageTokens, stored: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, history := guardRig(t, c.learned)
			price := provider.ImagePrice(c.learned)
			reply := shown(sessionsv1.Role_ROLE_ASSISTANT, guardReply, 0)
			target := (contexts.Estimate(history, c.low, nil) + contexts.Estimate(history, c.high, nil)) / 2
			list := []*sessionsv1.Message{paddedSummary(target, price, reply), reply}
			o.engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: list}, nil
			}
			out := o.compressBeside(t, o.engine)
			if out.stored != c.stored || (!c.stored && out.reason != "refused") {
				t.Fatalf("a summary of %d tokens over a transcript of %d at %d tokens an image came to %q, stored %v", contexts.Estimate(list, price, nil),
					contexts.Estimate(history, price, nil), price, out.reason, out.stored)
			}
			outcome := lastOutcome(t, o.engine.scriptedEngine)
			want := contexts.Outcome{Refused: true}
			if c.stored {
				want = contexts.Outcome{Stored: true, Size: contexts.Sized{Tokens: contexts.Estimate(list, price, nil), Image: price}}
			}
			if outcome != want {
				t.Errorf("the compaction was settled as %+v, not %+v", outcome, want)
			}
			if held := o.history(t); c.stored == (len(held) == len(history)) {
				t.Errorf("the session holds %d messages after a compaction that stored %v", len(held), c.stored)
			}
		})
	}
}

// A compaction that came out larger than the transcript is handed to the engine to shrink under the transcript's size at the learned price,
// and what it shrank to is weighed at that same price: kept where each picture costs more than the default, refused at the default price
// where the same messages would not shrink the transcript (owner's item 4: the salvage guard priced with the learned price; upstream
// _salvage_compressed_transcript, agent/conversation_compression.py, one estimator for the budget and the candidate)
func TestTheSalvageIsBudgetedAndWeighedAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		stored  bool
	}{
		{name: "dearer pictures learned", learned: 4000, stored: true},
		{name: "the default price"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, history := guardRig(t, c.learned)
			price := provider.ImagePrice(c.learned)
			reply := shown(sessionsv1.Role_ROLE_ASSISTANT, guardReply, 0)
			grown := []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, strings.Repeat("everything ", 20_000), 0), reply}
			target := (contexts.Estimate(history, provider.ImageTokens, nil) + contexts.Estimate(history, 4000, nil)) / 2
			salvaged := []*sessionsv1.Message{paddedSummary(target, price, reply), reply}
			o.engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: grown}, nil
			}
			engine := &salvageEngine{occupancyEngine: o.engine, out: salvaged}
			out := o.compressBeside(t, engine)
			if out.stored != c.stored || (!c.stored && out.reason != "refused") {
				t.Fatalf("the salvaged compaction came to %q, stored %v", out.reason, out.stored)
			}
			if budgets, want := engine.asked(), contexts.Estimate(history, price, nil); len(budgets) != 1 || budgets[0] != want {
				t.Errorf("the engine was asked to shrink the compaction under %v, not once under the transcript's %d tokens at %d an image",
					budgets, want, price)
			}
			outcome := lastOutcome(t, o.engine.scriptedEngine)
			want := contexts.Outcome{Refused: true}
			if c.stored {
				want = contexts.Outcome{Stored: true, Size: contexts.Sized{Tokens: contexts.Estimate(salvaged, price, nil), Image: price}}
			}
			if outcome != want {
				t.Errorf("the compaction was settled as %+v, not %+v", outcome, want)
			}
		})
	}
}

// The newest reply the user was shown, which the engine folded away, is put back after the summary unless it would stop the compaction
// shrinking the transcript, weighed at the learned price: with dearer pictures learned the pictures the summary dropped leave room for it,
// and at the default price the same summary has none, so the reply stays out and the summary is stored alone (owner's item 4: keepReply
// priced with the learned price; upstream _reinsert_last_assistant_reply, agent/conversation_compression.py, "would stop this compaction
// from shrinking the transcript")
func TestTheNewestReplyIsPutBackWhereTheLearnedPriceLeavesRoom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		kept    bool
	}{
		{name: "dearer pictures learned", learned: 4000, kept: true},
		{name: "the default price"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, history := guardRig(t, c.learned)
			reply := shown(sessionsv1.Role_ROLE_ASSISTANT, guardReply, 0)
			room := contexts.Estimate([]*sessionsv1.Message{reply}, provider.ImageTokens, nil)
			alone := paddedSummary(contexts.Estimate(history, provider.ImageTokens, nil)-room/2, provider.ImageTokens)
			o.engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: []*sessionsv1.Message{alone}}, nil
			}
			if out := o.compressBeside(t, o.engine); !out.stored {
				t.Fatalf("the compaction came to %q, not stored", out.reason)
			}
			held := o.history(t)
			kept := false
			for _, m := range held {
				if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(m.GetText()) == strings.TrimSpace(guardReply) {
					kept = true
				}
			}
			if kept != c.kept {
				t.Errorf("at %d tokens an image the stored compaction keeps the newest reply: %v, not %v", provider.ImagePrice(c.learned), kept,
					c.kept)
			}
		})
	}
}
