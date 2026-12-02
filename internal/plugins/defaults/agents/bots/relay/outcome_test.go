package relay

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/runner"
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
		{"stopped by a person is cancelled", runner.Reply{Stopped: true, Halt: runner.HaltAsked, Failure: "Stopped."}, true, 0, false,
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
