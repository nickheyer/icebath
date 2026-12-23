package server

import (
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	profiles "github.com/lotekrelay/icebath/v2/internal/profile"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
)

// delivered returns how many messages to or from the default profile's bot the store keeps.
func delivered(t *testing.T, v *Verbs) int {
	t.Helper()
	found, err := v.store.List(t.Context(), mail.Filter{Profile: profiles.Default, Limit: 50})
	if err != nil {
		t.Fatalf("listing the messages of the default bot: %v", err)
	}
	return len(found)
}

// TestResendActsOncePerRequestID verifies that Resend sent again with the same request ID gets the first answer and queues the message
// once under one new ID, while another request ID and a request with no request ID each send it again under another new ID.
func TestResendActsOncePerRequestID(t *testing.T) {
	v, client := watched(t)
	ctx := t.Context()
	target, ok := v.bots.Here(profiles.Default)
	if !ok {
		t.Fatal("the default profile is not a bot")
	}
	refused := relay.Compose(mail.Author{Kind: mail.FromPerson, Profile: "helper", Handle: "helper", Name: "Helper"}, target, "Hello.")
	if _, err := v.store.Withhold(ctx, refused, mail.Suppressed, "Failure reports are off for this bot."); err != nil {
		t.Fatalf("recording a withheld message: %v", err)
	}
	resend := func(id string) *botsv1.ResendResponse {
		t.Helper()
		answer, err := client.Resend(ctx, &botsv1.ResendRequest{Profile: "helper", Id: refused.ID, RequestId: id})
		if err != nil {
			t.Fatalf("resending the withheld message with request ID %q: %v", id, err)
		}
		return answer
	}
	first, again := resend("resend-a"), resend("resend-a")
	if !proto.Equal(first, again) || first.GetMessage().GetId() == refused.ID || delivered(t, v) != 2 {
		t.Fatalf("Resend sent twice with resend-a = %v then %v with %d messages kept, want the first answer twice and one new message",
			first, again, delivered(t, v))
	}
	other := resend("resend-b")
	if other.GetMessage().GetId() == first.GetMessage().GetId() || delivered(t, v) != 3 {
		t.Errorf("Resend with resend-b = %v with %d messages kept, want another new message", other, delivered(t, v))
	}
	bare := resend("")
	if bare.GetMessage().GetId() == other.GetMessage().GetId() || delivered(t, v) != 4 {
		t.Errorf("Resend with no request ID = %v with %d messages kept, want another new message", bare, delivered(t, v))
	}
}

// TestBotCommandsActOncePerRequestID verifies that Command sent again with the same request ID gets the first output and sends the
// message it names once, while another request ID and a request with no request ID each send it again.
func TestBotCommandsActOncePerRequestID(t *testing.T) {
	v, client := watched(t)
	ctx := t.Context()
	command := func(id string) *botsv1.CommandResponse {
		t.Helper()
		answer, err := client.Command(ctx, &botsv1.CommandRequest{Profile: profiles.Default, Words: "send default Hello there.",
			RequestId: id})
		if err != nil || !answer.GetOk() {
			t.Fatalf("/bots send with request ID %q = %v, %v, want the message sent", id, answer, err)
		}
		return answer
	}
	first, again := command("command-a"), command("command-a")
	if !proto.Equal(first, again) || delivered(t, v) != 1 {
		t.Fatalf("Command sent twice with command-a = %v then %v with %d messages kept, want the first output twice and one message",
			first, again, delivered(t, v))
	}
	if other := command("command-b"); other.GetOutput() == first.GetOutput() || delivered(t, v) != 2 {
		t.Errorf("Command with command-b = %v with %d messages kept, want a second message", other, delivered(t, v))
	}
	if bare := command(""); bare.GetOutput() == first.GetOutput() || delivered(t, v) != 3 {
		t.Errorf("Command with no request ID = %v with %d messages kept, want a third message", bare, delivered(t, v))
	}
}

// TestRemoveAndStopActOncePerRequestID verifies that Remove and Stop sent again with the request ID of an earlier request get that
// request's answer, where running again finds the bot off the roster or the message ended, and that another request ID, and none, run
// again and are refused.
func TestRemoveAndStopActOncePerRequestID(t *testing.T) {
	v, client := watched(t)
	ctx := t.Context()
	if _, err := client.Add(ctx, &botsv1.AddRequest{Profile: profiles.Default, Name: "helper"}); err != nil {
		t.Fatalf("adding the helper bot: %v", err)
	}
	remove := func(id string) (*botsv1.RemoveResponse, error) {
		return client.Remove(ctx, &botsv1.RemoveRequest{Profile: profiles.Default, Bot: "helper", RequestId: id})
	}
	removed, err := remove("remove-a")
	if err != nil {
		t.Fatalf("removing the helper bot: %v", err)
	}
	if again, err := remove("remove-a"); err != nil || !proto.Equal(again, removed) {
		t.Fatalf("Remove sent again with remove-a = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Remove of a removed bot with request ID %q = %v, want NotFound", id, err)
		}
	}

	target, ok := v.bots.Here(profiles.Default)
	if !ok {
		t.Fatal("the default profile is not a bot")
	}
	queued := relay.Compose(mail.Author{Kind: mail.FromPerson, Profile: "helper", Handle: "helper", Name: "Helper"}, target, "Hello.")
	if _, _, err := v.store.Admit(ctx, queued, mail.Guard{}); err != nil {
		t.Fatalf("queuing a message: %v", err)
	}
	stop := func(id string) (*botsv1.StopResponse, error) {
		return client.Stop(ctx, &botsv1.StopRequest{Profile: profiles.Default, Id: queued.ID, RequestId: id})
	}
	stopped, err := stop("stop-a")
	if err != nil {
		t.Fatalf("stopping the queued message: %v", err)
	}
	if again, err := stop("stop-a"); err != nil || !proto.Equal(again, stopped) {
		t.Fatalf("Stop sent again with stop-a = %v, %v, want the first answer %v", again, err, stopped)
	}
	for _, id := range []string{"stop-b", ""} {
		if _, err := stop(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Stop of an ended message with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}
}
