package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// salvageEngine is a mock compaction engine that records Salvage budget arguments and returns canned output.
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

// asked returns the budgets passed to Salvage.
func (e *salvageEngine) asked() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]int(nil), e.budgets...)
}

// guardReply is the latest assistant message stored by guardRig.
var guardReply = strings.Repeat("The second dashboard shows the queue draining after the restart. ", 6)

// guardRig creates an occupancyRig with two image-bearing turns and optionally teaches a custom per-image token cost.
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
			t.Fatalf("learned image cost = %d, want %d", got, learned)
		}
	}
	o.step(t)
	return o, o.history(t)
}

// paddedSummary builds a user summary message sized so its estimated token count with after reaches target.
func paddedSummary(target, image int, after ...*sessionsv1.Message) *sessionsv1.Message {
	label := "Summary of the dashboards so far: "
	base := contexts.Estimate(append([]*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, label, 0)}, after...), image, nil)
	return shown(sessionsv1.Role_ROLE_USER, label+strings.Repeat("x", 4*max(target-base, 0)), 0)
}

// compressBeside runs a background compaction pass on the rig using engine.
func (o *occupancyRig) compressBeside(t *testing.T, engine contexts.Engine) compressed {
	t.Helper()
	env := o.step(t)
	out, err := o.a.compress(t.Context(), o.r, o.settings, env, engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute,
		ceiling: time.Minute})
	if err != nil {
		t.Fatalf("compress failed: %v", err)
	}
	return out
}

// lastOutcome returns the final Outcome reported to e.
func lastOutcome(t *testing.T, e *scriptedEngine) contexts.Outcome {
	t.Helper()
	outcomes := e.outcomes()
	if len(outcomes) == 0 {
		t.Fatal("no compaction outcome recorded")
	}
	return outcomes[len(outcomes)-1]
}

// Verify that the would-grow compaction guard prices images using the learned per-route token cost.
func TestTheWouldGrowGuardWeighsPicturesAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		// Summary size is targeted halfway between the transcript estimate at these two image costs.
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
				t.Fatalf("summary=%d tokens vs transcript=%d tokens at %d/image: reason=%q stored=%v", contexts.Estimate(list, price, nil),
					contexts.Estimate(history, price, nil), price, out.reason, out.stored)
			}
			outcome := lastOutcome(t, o.engine.scriptedEngine)
			want := contexts.Outcome{Refused: true}
			if c.stored {
				want = contexts.Outcome{Stored: true, Size: contexts.Sized{Tokens: contexts.Estimate(list, price, nil), Image: price}}
			}
			if outcome != want {
				t.Errorf("compaction outcome = %+v, want %+v", outcome, want)
			}
			if held := o.history(t); c.stored == (len(held) == len(history)) {
				t.Errorf("history len = %d after stored=%v", len(held), c.stored)
			}
		})
	}
}

// Verify that compaction salvage budgets and checks use the learned image token cost.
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
				t.Fatalf("salvaged compaction: reason=%q stored=%v", out.reason, out.stored)
			}
			if budgets, want := engine.asked(), contexts.Estimate(history, price, nil); len(budgets) != 1 || budgets[0] != want {
				t.Errorf("salvage budgets = %v, want [%d] (at %d/image)", budgets, want, price)
			}
			outcome := lastOutcome(t, o.engine.scriptedEngine)
			want := contexts.Outcome{Refused: true}
			if c.stored {
				want = contexts.Outcome{Stored: true, Size: contexts.Sized{Tokens: contexts.Estimate(salvaged, price, nil), Image: price}}
			}
			if outcome != want {
				t.Errorf("compaction outcome = %+v, want %+v", outcome, want)
			}
		})
	}
}

// Verify that keepReply reinserts the latest assistant reply only when it fits within the learned-price compaction savings.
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
				t.Fatalf("compaction failed with reason %q, want stored", out.reason)
			}
			held := o.history(t)
			kept := false
			for _, m := range held {
				if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(m.GetText()) == strings.TrimSpace(guardReply) {
					kept = true
				}
			}
			if kept != c.kept {
				t.Errorf("at %d tokens/image kept=%v, want %v", provider.ImagePrice(c.learned), kept, c.kept)
			}
		})
	}
}
