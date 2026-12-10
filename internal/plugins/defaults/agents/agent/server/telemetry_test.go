package server

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The record of a compaction that rewrote the session measures what it replaced and what it stored at the one price an image cost as the
// attempt began, though another is learned before the record is written, each message with the reasoning it replays on the run's wire: the
// wire's figure for a stored message it priced, the readable reasoning of a reply stored since, and with no figures from the wire the newest
// reply's readable reasoning alone. A session that shares no price measures each picture at the default (owner's item 4: compression
// telemetry priced with the learned price; upstream _emit_attempt_telemetry, agent/conversation_compression_telemetry.py, tokens_before and
// tokens_after from the one estimator)
func TestACompactionRecordIsMeasuredAtThePriceItBeganWith(t *testing.T) {
	t.Parallel()
	reply := func(id int64, text, reasoning string) *sessionsv1.Message {
		return &sessionsv1.Message{Id: id, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: reasoning}
	}
	question := func(id int64, text string, pictures int) *sessionsv1.Message {
		m := shown(sessionsv1.Role_ROLE_USER, text, pictures)
		m.Id = id
		return m
	}
	before := []*sessionsv1.Message{question(1, "What do these two charts show?", 2), reply(2, "The queue backs up at noon.", "compare peaks"),
		question(3, "And this one?", 1), reply(4, "It drains after the restart.", "look at the slope after the restart")}
	after := []*sessionsv1.Message{question(0, "Summary: the queue backed up at noon and drained after the restart.", 1),
		reply(4, "It drains after the restart.", "look at the slope after the restart"), reply(9, "Anything else?", "a reply stored since")}
	wired := replays{stored: []int{0, 30, 0, 45}, byID: map[int64]int{1: 0, 2: 30, 3: 0, 4: 45}}
	for _, c := range []struct {
		name string
		// began is the price learned as the attempt began, nil for a session that shares none; learned the one learned before the record
		began, learned *int
		replay         replays
		image          int
		// The reasoning each message of before and after replays as the record must price it, nil for the newest reply's readable
		// reasoning alone
		replayedBefore, replayedAfter []int
	}{
		{name: "a dearer price learned before, a cheaper one during", began: new(4000), learned: new(900), replay: wired, image: 4000,
			replayedBefore: []int{0, 30, 0, 45}, replayedAfter: []int{0, 45, contexts.EstimateText("a reply stored since")}},
		{name: "none learned before, one during", began: new(0), learned: new(4000), replay: wired, image: provider.ImageTokens,
			replayedBefore: []int{0, 30, 0, 45}, replayedAfter: []int{0, 45, contexts.EstimateText("a reply stored since")}},
		{name: "no reasoning figures from the wire", began: new(4000), learned: new(900), image: 4000},
		{name: "no shared price", image: provider.ImageTokens, replay: wired, replayedBefore: []int{0, 30, 0, 45},
			replayedAfter: []int{0, 45, contexts.EstimateText("a reply stored since")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var cost *contexts.ImageCost
			if c.began != nil {
				cost = &contexts.ImageCost{}
				cost.Set(*c.began)
			}
			att := newAttempt(&contexts.Env{Session: "s1", Image: cost}, nil, compressing{trigger: "manual", force: true}, hooks.RouteOwn)
			if c.learned != nil {
				cost.Set(*c.learned)
			}
			att.replay = c.replay
			rewritten := true
			record := att.record(attemptEnd{status: "committed", split: "in_place_committed", before: before, after: after,
				rewritten: &rewritten}, 0)
			wantBefore, wantAfter := contexts.Estimate(before, c.image, c.replayedBefore), contexts.Estimate(after, c.image, c.replayedAfter)
			if record["tokens_before"] != wantBefore || record["tokens_after"] != wantAfter || record["tokens_reclaimed"] != wantBefore-wantAfter {
				t.Errorf("the record measured %v tokens before, %v after and %v reclaimed, not %d, %d and %d at %d tokens an image",
					record["tokens_before"], record["tokens_after"], record["tokens_reclaimed"], wantBefore, wantAfter, wantBefore-wantAfter, c.image)
			}
			if record["messages_before"] != len(before) || record["messages_after"] != len(after) || record["token_count_method"] != "estimate_rough" {
				t.Errorf("the record counts %v messages before and %v after by %v", record["messages_before"], record["messages_after"],
					record["token_count_method"])
			}
		})
	}
}
