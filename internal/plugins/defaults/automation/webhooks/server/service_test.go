package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
)

// noticeTargets offers the notice delivery target, where a webhook that names no destination delivers.
type noticeTargets struct{}

func (noticeTargets) Sources() []runner.Source { return nil }

func (noticeTargets) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: noticeTarget, Title: "Notice", Deliver: func(context.Context, *config.Config, string, runner.Delivery) error {
		return nil
	}}}
}

// renewing is a webhook kind that keeps subscriptions Renew refreshes, with change types of its own.
type renewing struct{}

func (renewing) Kinds() []Kind {
	return []Kind{{Name: "tracked", Title: "Tracked", About: "Subscriptions kept with a service", Changes: []string{"created", "deleted"},
		Renew: func(context.Context, *config.Config, *Hook) (string, error) { return "Renewed 1 subscription.", nil }}}
}

// saving returns a webhook service for a profile of the test's own, which knows signed webhooks and the notice target.
func saving(t *testing.T) (*config.Config, *Service, service) {
	t.Helper()
	cfg, host, s := testService(t)
	host.Register(noticeTargets{})
	s.Register(posted{})
	return cfg, s, service{hooks: s}
}

// TestAWebhookSavedWithOnlyANameIsOnAndDeliversToNotices verifies that a webhook saved over the RPC with nothing but its name is on,
// delivers to icebath's notices, and accepts a signed event sent to it at once, which starts a run, while local keeps answers in the run
// history and disabled turns a webhook off, so it refuses the same event and starts nothing.
func TestAWebhookSavedWithOnlyANameIsOnAndDeliversToNotices(t *testing.T) {
	cfg, s, srv := saving(t)
	drv := newFakeDriver()
	s.host.Register(drv)
	ctx := t.Context()
	saved, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}})
	if err != nil {
		t.Fatal(err)
	}
	if made := saved.GetHook(); made.GetDisabled() || made.GetDeliver() != noticeTarget || made.GetDeliverShown() == "" ||
		saved.GetSecret() == "" {
		t.Errorf("a webhook saved with only a name = %+v, secret %q, want it on, delivering to %s, with a secret", made,
			saved.GetSecret(), noticeTarget)
	}
	stored, err := storeOf(cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	if hook := stored["deploys"]; hook == nil || hook.Disabled || hook.Deliver != noticeTarget {
		t.Fatalf("the stored webhook = %+v, want it on and delivering to %s", hook, noticeTarget)
	}
	tested, err := srv.Test(ctx, &webhooksv1.TestRequest{Name: "deploys"})
	if err != nil || tested.GetStatus() != http.StatusAccepted {
		t.Fatalf("a signed event sent to the webhook saved with only a name = %+v, %v, want it accepted", tested, err)
	}
	if ran := drv.wait(t); ran.Origin != "deploys" || ran.Deliver != noticeTarget {
		t.Errorf("the accepted event ran %+v, want a run of deploys delivering to %s", ran, noticeTarget)
	}
	quiet, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "quiet", Deliver: runner.Local, Disabled: true}})
	if err != nil || quiet.GetHook().GetDeliver() != runner.Local || !quiet.GetHook().GetDisabled() {
		t.Fatalf("a webhook saved with local and disabled = %+v, %v, want it off and keeping answers local", quiet.GetHook(), err)
	}
	refused, err := srv.Test(ctx, &webhooksv1.TestRequest{Name: "quiet"})
	if err != nil || refused.GetStatus() != http.StatusForbidden || !strings.Contains(refused.GetAnswer(), "disabled") {
		t.Errorf("a signed event sent to the disabled webhook = %+v, %v, want it refused as disabled", refused, err)
	}
	if runs := drv.count(); runs != 1 {
		t.Errorf("the webhooks started %d runs, want only the one of the webhook that is on", runs)
	}
}

// TestKindsTellTheirChangeTypesAndRenewal verifies that List reports each kind's change types and whether it renews subscriptions, and
// that Renew refuses a webhook whose kind keeps none with FailedPrecondition while it renews one whose kind does.
func TestKindsTellTheirChangeTypesAndRenewal(t *testing.T) {
	_, s, srv := saving(t)
	s.Register(renewing{})
	ctx := t.Context()
	listed, err := srv.List(ctx, &webhooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]*webhooksv1.Kind{}
	for _, kind := range listed.GetKinds() {
		kinds[kind.GetName()] = kind
	}
	if signed := kinds[Signed]; signed == nil || signed.GetRenews() || len(signed.GetChanges()) != 0 {
		t.Errorf("the signed kind = %+v, want no renewal and no change types", signed)
	}
	if tracked := kinds["tracked"]; tracked == nil || !tracked.GetRenews() || !slices.Equal(tracked.GetChanges(), []string{"created", "deleted"}) {
		t.Errorf("the tracked kind = %+v, want renewal and its change types", tracked)
	}
	if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Renew(ctx, &webhooksv1.NameRequest{Name: "deploys"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("renewing a signed webhook = %v, want FailedPrecondition", err)
	}
	if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "watched", Kind: "tracked"}}); err != nil {
		t.Fatal(err)
	}
	if renewed, err := srv.Renew(ctx, &webhooksv1.NameRequest{Name: "watched"}); err != nil || renewed.GetSaid() != "Renewed 1 subscription." {
		t.Errorf("renewing a tracked webhook = %+v, %v, want it renewed", renewed, err)
	}
}

// TestWebhookVerbsManageAWebhook verifies that the /webhooks verbs add, edit, turn off and on, show, sign and remove a webhook through the
// service, that a caller who may only read is refused a change, and that a chat user sees a new secret masked.
func TestWebhookVerbsManageAWebhook(t *testing.T) {
	cfg, s, srv := saving(t)
	ctx := t.Context()
	said, err := s.Verbs(ctx, cfg, `add deploys events=push,release prompt="Summarize {head_commit.message}" coalesce_window=30`, false,
		true)
	if err != nil || !strings.Contains(said, "Created webhook deploys") || !strings.Contains(said, "Secret, shown this once: ") {
		t.Fatalf("/webhooks add = %q, %v, want the webhook created with its secret shown", said, err)
	}
	read := func() *webhooksv1.Hook {
		t.Helper()
		listed, err := srv.List(ctx, &webhooksv1.ListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, hook := range listed.GetHooks() {
			if hook.GetName() == "deploys" {
				return hook
			}
		}
		return nil
	}
	hook := read()
	if hook == nil || !slices.Equal(hook.GetEvents(), []string{"push", "release"}) || hook.GetPrompt() != "Summarize {head_commit.message}" ||
		hook.GetDeliver() != noticeTarget {
		t.Fatalf("the added webhook = %+v, want its events, prompt and the notice target", hook)
	}
	if _, err := s.Verbs(ctx, cfg, "edit deploys deliver=local toolsets=none", false, true); err != nil {
		t.Fatal(err)
	}
	if hook = read(); hook.GetDeliver() != runner.Local || !hook.GetRestricted() || len(hook.GetToolsets()) != 0 ||
		hook.GetPrompt() != "Summarize {head_commit.message}" {
		t.Errorf("the edited webhook = %+v, want it local with no toolsets and its prompt kept", hook)
	}
	if _, err := s.Verbs(ctx, cfg, "disable deploys", false, true); err != nil || !read().GetDisabled() {
		t.Errorf("/webhooks disable = %v, want the webhook off", err)
	}
	if _, err := s.Verbs(ctx, cfg, "enable deploys", false, true); err != nil || read().GetDisabled() {
		t.Errorf("/webhooks enable = %v, want the webhook on", err)
	}
	if said, err := s.Verbs(ctx, cfg, "show deploys", true, true); err != nil || !strings.Contains(said, "Events: push, release") {
		t.Errorf("/webhooks show = %q, %v, want the webhook's events", said, err)
	}
	if said, err := s.Verbs(ctx, cfg, "sign deploys", true, true); err != nil || !strings.Contains(said, "How a sender signs") {
		t.Errorf("/webhooks sign = %q, %v, want the signing instructions", said, err)
	}
	if _, err := s.Verbs(ctx, cfg, "remove deploys", true, true); err == nil || !strings.Contains(err.Error(), "may only read") {
		t.Errorf("/webhooks remove from a caller who may only read = %v, want it refused", err)
	}
	chat := tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"})
	if said, err := s.Verbs(chat, cfg, "rotate deploys", false, false); err != nil || strings.Contains(said, "shown this once") ||
		!strings.Contains(said, File(cfg)) {
		t.Errorf("/webhooks rotate for a chat user = %q, %v, want the new secret masked", said, err)
	}
	if _, err := s.Verbs(ctx, cfg, "remove deploys", false, true); err != nil || read() != nil {
		t.Errorf("/webhooks remove = %v, want the webhook gone", err)
	}
}

// TestWatchSendsTheWebhooksAgainOnlyWhenTheyChange verifies that Watch sends the List answer at once, sends it again once a webhook is
// saved, sends nothing more while nothing changes, and sends it again when the webhook is turned off, rotated and removed.
func TestWatchSendsTheWebhooksAgainOnlyWhenTheyChange(t *testing.T) {
	_, s, srv := saving(t)
	s.Changing(hooks.NewChanges())
	services := connect.NewServer()
	webhooksv1connect.RegisterWebhooksServiceHandler(services, srv)
	client := webhooksv1connect.NewWebhooksServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, &webhooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || len(first.GetHooks()) != 0 {
		t.Fatalf("the first answer = %+v, %v, want no webhook", first, err)
	}
	if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}}); err != nil {
		t.Fatal(err)
	}
	second, err := stream.Receive()
	if err != nil || len(second.GetHooks()) != 1 || second.GetHooks()[0].GetName() != "deploys" {
		t.Fatalf("the answer after the save = %+v, %v, want the webhook deploys", second, err)
	}
	// One reader takes every later answer, so no two receives of the stream ever run at once.
	more := make(chan *webhooksv1.ListResponse, 8)
	go func() {
		for {
			again, err := stream.Receive()
			if err != nil {
				close(more)
				return
			}
			more <- again
		}
	}()
	next := func(what string) *webhooksv1.ListResponse {
		t.Helper()
		select {
		case answer, ok := <-more:
			if !ok {
				t.Fatalf("the stream ended before the answer after %s", what)
			}
			return answer
		case <-time.After(10 * time.Second):
			t.Fatalf("Watch sent nothing after %s", what)
		}
		return nil
	}
	select {
	case again := <-more:
		t.Fatalf("Watch sent the answer again with nothing changed: %+v", again)
	case <-time.After(2 * time.Second):
	}
	// Turning the webhook off, rotating its secret and removing it each reach the stream.
	hook := second.GetHooks()[0]
	off := proto.CloneOf(hook)
	off.Disabled = true
	turnedOff, err := srv.Save(ctx, &webhooksv1.SaveRequest{Original: "deploys", Hook: off, Revision: hook.GetRevision()})
	if err != nil {
		t.Fatal(err)
	}
	if turned := next("turning the webhook off"); len(turned.GetHooks()) != 1 || !turned.GetHooks()[0].GetDisabled() {
		t.Fatalf("the answer after turning the webhook off = %+v, want it off", turned)
	}
	if _, err := srv.Rotate(ctx, &webhooksv1.NameRequest{Name: "deploys"}); err != nil {
		t.Fatal(err)
	}
	if rotated := next("rotating the secret"); len(rotated.GetHooks()) != 1 ||
		rotated.GetHooks()[0].GetRevision() == turnedOff.GetHook().GetRevision() {
		t.Fatalf("the answer after rotating the secret = %+v, want a new revision", rotated)
	}
	if _, err := srv.Remove(ctx, &webhooksv1.NameRequest{Name: "deploys"}); err != nil {
		t.Fatal(err)
	}
	if removed := next("removing the webhook"); len(removed.GetHooks()) != 0 {
		t.Fatalf("the answer after removing the webhook = %+v, want no webhook", removed)
	}
}

// TestWatchDeliveriesSendsTheDeliveriesAgainWhenAnEventArrives verifies that WatchDeliveries sends the deliveries at once, sends them
// again as an event arrives until it is recorded as accepted, sends nothing more while nothing changes, and ends cleanly when the
// client cancels it.
func TestWatchDeliveriesSendsTheDeliveriesAgainWhenAnEventArrives(t *testing.T) {
	_, s, srv := saving(t)
	s.Changing(hooks.NewChanges())
	drv := newFakeDriver()
	s.host.Register(drv)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := srv.Save(ctx, &webhooksv1.SaveRequest{Hook: &webhooksv1.Hook{Name: "deploys"}}); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	webhooksv1connect.RegisterWebhooksServiceHandler(services, srv)
	client := webhooksv1connect.NewWebhooksServiceClient(connect.NewClient(connectinprocess.New(services)))
	watching, stop := context.WithCancel(ctx)
	defer stop()
	stream, err := client.WatchDeliveries(watching, &webhooksv1.DeliveriesRequest{Name: "deploys"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || len(first.GetDeliveries()) != 0 {
		t.Fatalf("the first answer = %+v, %v, want no delivery", first, err)
	}
	if tested, err := srv.Test(ctx, &webhooksv1.TestRequest{Name: "deploys", Event: "push"}); err != nil ||
		tested.GetStatus() != http.StatusAccepted {
		t.Fatalf("the test event = %+v, %v, want it accepted", tested, err)
	}
	drv.wait(t)
	for {
		next, err := stream.Receive()
		if err != nil {
			t.Fatalf("the stream ended before the event was recorded as accepted: %v", err)
		}
		if listed := next.GetDeliveries(); len(listed) == 1 && listed[0].GetStatus() == statusAccepted {
			if listed[0].GetHook() != "deploys" || listed[0].GetEvent() != "push" || listed[0].GetRun() == "" {
				t.Fatalf("the accepted delivery = %+v, want the push event of deploys with its run", listed[0])
			}
			break
		}
	}
	more := make(chan *webhooksv1.DeliveriesResponse, 1)
	ended := make(chan error, 1)
	go func() {
		for {
			again, err := stream.Receive()
			if err != nil {
				ended <- err
				return
			}
			more <- again
		}
	}()
	select {
	case again := <-more:
		t.Fatalf("WatchDeliveries sent the answer again with nothing changed: %+v", again)
	case <-time.After(2 * time.Second):
	}
	stop()
	select {
	case <-ended:
	case again := <-more:
		t.Fatalf("WatchDeliveries sent an answer after the client canceled it: %+v", again)
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end after the client canceled it")
	}
}
