package server

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

func TestListenerRecoversHeldEventsAfterRestart(t *testing.T) {
	cfg := profiled(t)
	if err := cfg.Set(webhooksconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(webhooksconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	defer host.Close()
	s := &Service{config: cfg, host: host, boxes: map[string]func(){}}
	defer s.release()
	ctx := t.Context()
	if err := s.hold(cfg, &Hook{Name: "removed"}, nil, []byte("{}"), "id", "first"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(heldFolder(cfg), "first.json")
	if err := os.Rename(path, path+takingExt); err != nil {
		t.Fatal(err)
	}
	release, free, err := fsx.TryLock(filepath.Join(heldFolder(cfg), "replay.lock"))
	if err != nil || !free {
		t.Fatalf("replay lock: free=%v, err=%v", free, err)
	}
	s.keep(ctx)
	s.replays.Wait()
	release()
	if !fsx.Exists(path + takingExt) {
		t.Fatal("listener reclaimed an event while a replay still held the lock")
	}
	paused := true
	s.Pausing(func(string) bool { return paused })
	s.keep(ctx)
	s.replays.Wait()
	if s.Held(cfg) != 1 {
		t.Fatal("listener processed a paused event")
	}
	paused = false
	s.keep(ctx)
	s.replays.Wait()
	if s.Held(cfg) != 0 {
		t.Fatal("listener left the orphaned event waiting for another pause cycle")
	}
}

func TestPausedWebhookFailsClosedWhenQueueCannotBeWritten(t *testing.T) {
	cfg := profiled(t)
	ctx := t.Context()
	s := &Service{config: cfg, bound: "127.0.0.1:8080"}
	s.Pausing(func(string) bool { return true })
	hook := &Hook{Name: "build", Unsigned: true}
	if err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		hooks[hook.Name] = hook
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(heldFolder(cfg), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.receive(ctx, cfg, hook.Name, http.Header{}, []byte("{}")); code != http.StatusServiceUnavailable {
		t.Fatalf("failed queue write returned HTTP %d", code)
	}
	entry, _, err := journalOf(cfg).admit(ctx, Received{ID: "1", Hook: hook.Name, At: time.Now()}, 5)
	if err != nil {
		t.Fatal(err)
	}
	s.settled(&arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, id: "1", entry: entry}, 2, nil)
	events, err := s.Events(cfg, hook.Name)
	if err != nil || len(events) != 2 || events[0].Status != statusFailed || events[1].Status != statusFailed {
		t.Fatalf("journal after blocked queue writes: %+v, %v", events, err)
	}
}

// TestAWebhookRunIsAdmittedForItsRoute verifies that webhook runs use the route principal without a request ID.
func TestAWebhookRunIsAdmittedForItsRoute(t *testing.T) {
	s := &Service{}
	for _, deliver := range []string{"", "telegram:42"} {
		request := s.request(&arrival{profile: "default", hook: &Hook{Name: "deploys"}, event: "push", deliver: deliver}, "Pushed.")
		if request.Principal != authority.PrincipalWebhook.With("deploys") || request.Principal.Kind() != authority.PrincipalWebhook ||
			request.Principal.Subject() != "deploys" || request.RequestID != "" {
			t.Fatalf("webhook deploys admitted for %q with request ID %q", request.Principal, request.RequestID)
		}
		if err := request.Principal.Check(); err != nil {
			t.Fatalf("webhook deploys principal rejected: %v", err)
		}
		want := cmp.Or(deliver, runner.Local)
		if request.Profile != "default" || request.Source != Source || request.Origin != "deploys" || request.Deliver != want ||
			request.Failure != want || !request.Unattended {
			t.Fatalf("unexpected request for webhook deploys: %+v", request)
		}
	}
}

// TestWebhookRunsActAsTheRouteNeverTheLocalUser verifies that the run a webhook event starts carries a sender naming its route, so
// what it schedules or files is held to that standing rather than the local user's, and that the sender is not marked as a bot, so an
// event never counts as a message in a bot exchange.
func TestWebhookRunsActAsTheRouteNeverTheLocalUser(t *testing.T) {
	s := &Service{}
	request := s.request(&arrival{profile: "default", hook: &Hook{Name: "deploys"}, event: "push"}, "Pushed.")
	if want := (tools.Author{ID: "webhook:deploys", Name: "Webhook deploys"}); request.Author != want {
		t.Fatalf("webhook run author = %+v, want %+v", request.Author, want)
	}
}

type fakeDriver struct {
	mu       sync.Mutex
	requests []runner.Request
	ran      chan runner.Request
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{ran: make(chan runner.Request, 16)}
}

func (*fakeDriver) Sources() []runner.Source { return nil }

func (d *fakeDriver) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	d.mu.Lock()
	d.requests = append(d.requests, run.Request)
	d.mu.Unlock()
	select {
	case d.ran <- run.Request:
	default:
	}
	return runner.Reply{Text: "ok"}, nil
}

func (*fakeDriver) Note(context.Context, string, string) error { return nil }
func (*fakeDriver) Idle(string) bool                           { return true }

func (d *fakeDriver) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.requests)
}

func (d *fakeDriver) wait(t *testing.T) runner.Request {
	t.Helper()
	select {
	case req := <-d.ran:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake driver to execute run")
		return runner.Request{}
	}
}

type fakeDeliverer struct{}

func (fakeDeliverer) Sources() []runner.Source { return nil }
func (fakeDeliverer) Targets(*config.Config) []runner.Target {
	return []runner.Target{{
		Kind: "test",
		Rest: "room",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error {
			return nil
		},
	}}
}

func testService(t *testing.T) (*config.Config, *runner.Runner, *Service) {
	t.Helper()
	cfg := profiled(t)
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	s := &Service{config: cfg, host: host, boxes: map[string]func(){}}
	s.groups = newCoalescer(s.settle)
	t.Cleanup(func() { s.groups.stop("", func(*arrival, []string) {}) })
	return cfg, host, s
}

// journalOf returns the delivery journal of cfg's profile with no change carrier, for a test that reads or writes it directly.
func journalOf(cfg *config.Config) journal { return journal{cfg: cfg} }

func saveHook(t *testing.T, cfg *config.Config, hook *Hook) {
	t.Helper()
	if err := storeOf(cfg).Change(t.Context(), func(hooks map[string]*Hook) error {
		hooks[hook.Name] = hook
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func admitCoalesced(t *testing.T, cfg *config.Config, hookName, id string) string {
	t.Helper()
	j := journalOf(cfg)
	entry, _, err := j.admit(t.Context(), Received{ID: id, Hook: hookName, Event: "push", At: time.Now(), Code: http.StatusAccepted}, 30)
	if err != nil {
		t.Fatal(err)
	}
	j.update(t.Context(), entry, func(r *Received) { r.Status = statusCoalesced })
	return entry
}

// TestSettledGroupRunsTheRouteAsItIsNow verifies that a coalesced group re-evaluates the stored route at settle time instead of using
// stale prompt, toolsets, skills, or delivery settings captured when the event arrived.
func TestSettledGroupRunsTheRouteAsItIsNow(t *testing.T) {
	cfg, host, s := testService(t)
	drv := newFakeDriver()
	host.Register(drv)
	host.Register(fakeDeliverer{})
	ctx := t.Context()

	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oldTools := []string{"a", "b"}
	hook := &Hook{
		Name:     "build",
		Unsigned: true,
		Coalesce: &Coalesce{Key: "repo"},
		Prompt:   "old {repo}",
		Toolsets: &oldTools,
		Created:  created,
	}
	saveHook(t, cfg, hook)

	entry := admitCoalesced(t, cfg, hook.Name, "1")
	body := []byte(`{"repo":"x"}`)
	payload := map[string]any{"repo": "x"}
	first, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "1", entry, 1, nil)
	if !ok {
		t.Fatal("initial prepare failed")
	}

	newTools := []string{"a"}
	updated := &Hook{
		Name:     "build",
		Unsigned: true,
		Coalesce: &Coalesce{Key: "repo"},
		Prompt:   "new {repo}",
		Toolsets: &newTools,
		Skills:   []string{"s"},
		Deliver:  "test:room-2",
		Created:  created,
	}
	saveHook(t, cfg, updated)

	loaded, err := storeOf(cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	arrived, _, ok := s.prepare(ctx, cfg, loaded["build"], http.Header{}, body, payload, "push", "1", entry, 1, first)
	if !ok {
		t.Fatal("reloaded prepare failed")
	}
	req := s.request(arrived, arrived.prompt)
	if !slices.Equal(req.Toolsets, []string{"a"}) || !req.Restricted {
		t.Errorf("request toolsets = (%v, restricted=%v), want ([a], true)", req.Toolsets, req.Restricted)
	}
	if !slices.Equal(req.Skills, []string{"s"}) {
		t.Errorf("request skills = %v, want [s]", req.Skills)
	}
	if !strings.Contains(req.Text, "new x") || strings.Contains(req.Text, "old") {
		t.Errorf("request text = %q, want \"new x\" and not \"old\"", req.Text)
	}
	if req.Deliver != "test:room-2" {
		t.Errorf("request deliver = %q, want test:room-2", req.Deliver)
	}

	s.settled(first, 1, nil)
	dispatched := drv.wait(t)
	if !strings.Contains(dispatched.Text, "new x") || strings.Contains(dispatched.Text, "old") {
		t.Errorf("dispatched text = %q, want \"new x\" and not \"old\"", dispatched.Text)
	}
	if !slices.Equal(dispatched.Toolsets, []string{"a"}) || !dispatched.Restricted {
		t.Errorf("dispatched toolsets = (%v, restricted=%v), want ([a], true)", dispatched.Toolsets, dispatched.Restricted)
	}
	if !slices.Equal(dispatched.Skills, []string{"s"}) || dispatched.Deliver != "test:room-2" {
		t.Errorf("dispatched skills/deliver = (%v, %q), want ([s], test:room-2)", dispatched.Skills, dispatched.Deliver)
	}

	got, found := journalOf(cfg).find(entry)
	if !found {
		t.Fatal("journal entry missing after settle")
	}
	if got.Status == statusCoalesced || got.Status != statusAccepted || got.Run == "" || got.Reason != "Dispatched for 1 event in group." {
		t.Fatalf("journal entry after settle = %+v, want accepted with run ID and \"Dispatched for 1 event in group.\"", got)
	}
}

// TestSettledGroupIsDroppedByAFilterAddedWhileItWaited verifies event-type and JSON filters added while a group waited drop the group on settle.
func TestSettledGroupIsDroppedByAFilterAddedWhileItWaited(t *testing.T) {
	cfg, _, s := testService(t)
	ctx := t.Context()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	hook := &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Created: created}
	saveHook(t, cfg, hook)

	body := []byte(`{"repo":"x"}`)
	payload := map[string]any{"repo": "x"}

	older1 := admitCoalesced(t, cfg, hook.Name, "1a")
	newest1 := admitCoalesced(t, cfg, hook.Name, "1b")
	arr1, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "1b", newest1, 1, nil)
	if !ok {
		t.Fatal("prepare failed")
	}
	saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Events: []string{"release"}, Created: created})
	s.settled(arr1, 2, []string{older1})

	j := journalOf(cfg)
	gotNew, _ := j.find(newest1)
	if gotNew.Status != statusIgnored || gotNew.Reason != "Webhook does not accept push events." || gotNew.Code != http.StatusOK {
		t.Errorf("newest entry (Events filter) = %+v, want ignored / 200 / event refusal", gotNew)
	}
	gotOld, _ := j.find(older1)
	if gotOld.Status != statusIgnored || gotOld.Reason != "Superseded by a newer event in the same group." {
		t.Errorf("older entry (Events filter) = %+v, want ignored / superseded", gotOld)
	}

	// JSON Filters object that no longer matches the event payload.
	saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Created: created})
	older2 := admitCoalesced(t, cfg, hook.Name, "2a")
	newest2 := admitCoalesced(t, cfg, hook.Name, "2b")
	arr2, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "2b", newest2, 1, nil)
	if !ok {
		t.Fatal("prepare failed")
	}
	saveHook(t, cfg, &Hook{
		Name:     "build",
		Unsigned: true,
		Coalesce: &Coalesce{Key: "repo"},
		Filters:  json.RawMessage(`{"field":"repo","equals":"other"}`),
		Created:  created,
	})
	s.settled(arr2, 2, []string{older2})

	gotNew2, _ := j.find(newest2)
	if gotNew2.Status != statusIgnored || gotNew2.Reason != "Event did not match webhook filters." || gotNew2.Code != http.StatusOK {
		t.Errorf("newest entry (JSON filter) = %+v, want ignored / 200 / filter refusal", gotNew2)
	}
	gotOld2, _ := j.find(older2)
	if gotOld2.Status != statusIgnored || gotOld2.Reason != "Superseded by a newer event in the same group." {
		t.Errorf("older entry (JSON filter) = %+v, want ignored / superseded", gotOld2)
	}
}

// TestSettledGroupFailsWhenDeliveryTargetBecameInvalid verifies settle records 422 failure on the newest entry when Deliver became invalid.
func TestSettledGroupFailsWhenDeliveryTargetBecameInvalid(t *testing.T) {
	cfg, _, s := testService(t)
	ctx := t.Context()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	hook := &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Created: created}
	saveHook(t, cfg, hook)

	body := []byte(`{"repo":"x"}`)
	payload := map[string]any{"repo": "x"}
	older := admitCoalesced(t, cfg, hook.Name, "1")
	newest := admitCoalesced(t, cfg, hook.Name, "2")
	arr, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "2", newest, 1, nil)
	if !ok {
		t.Fatal("prepare failed")
	}

	saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Deliver: "missing-target:42", Created: created})
	s.settled(arr, 2, []string{older})

	j := journalOf(cfg)
	gotNew, _ := j.find(newest)
	if gotNew.Status != statusFailed || gotNew.Code != http.StatusUnprocessableEntity {
		t.Errorf("newest entry = %+v, want failed / 422", gotNew)
	}
	gotOld, _ := j.find(older)
	if gotOld.Status != statusIgnored {
		t.Errorf("older entry = %+v, want ignored", gotOld)
	}
}

// TestSettledGroupRefusesARouteMadeAgainUnderTheSameName verifies settle fails every entry when the route was recreated, taken over by a
// plugin, or shadowed by a settings-declared route.
func TestSettledGroupRefusesARouteMadeAgainUnderTheSameName(t *testing.T) {
	const wantReason = "Webhook was replaced by another route with the same name before coalesced events ran."
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	cases := []struct {
		name    string
		replace func(t *testing.T, cfg *config.Config)
	}{
		{
			name: "recreated with newer timestamp",
			replace: func(t *testing.T, cfg *config.Config) {
				saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, Created: t2})
			},
		},
		{
			name: "taken over by plugin owner",
			replace: func(t *testing.T, cfg *config.Config) {
				saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, Owner: "plugin-a", Created: t1})
			},
		},
		{
			name: "shadowed by declared route",
			replace: func(t *testing.T, cfg *config.Config) {
				if err := cfg.Set(webhooksconfig.Routes, map[string]any{
					"build": map[string]any{"unsigned": true, "enabled": true},
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, s := testService(t)
			ctx := t.Context()
			orig := &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Created: t1}
			saveHook(t, cfg, orig)

			body := []byte(`{"repo":"x"}`)
			payload := map[string]any{"repo": "x"}
			older := admitCoalesced(t, cfg, orig.Name, "1")
			newest := admitCoalesced(t, cfg, orig.Name, "2")
			arr, _, ok := s.prepare(ctx, cfg, orig, http.Header{}, body, payload, "push", "2", newest, 1, nil)
			if !ok {
				t.Fatal("prepare failed")
			}

			tc.replace(t, cfg)
			s.settled(arr, 2, []string{older})

			j := journalOf(cfg)
			for _, id := range []string{older, newest} {
				got, found := j.find(id)
				if !found || got.Status != statusFailed || got.Code != http.StatusNotFound || got.Reason != wantReason {
					t.Errorf("entry %s = %+v (found=%v), want failed / 404 / %q", id, got, found, wantReason)
				}
			}
		})
	}
}

// TestSettledGroupFollowsASwitchToDeliverOnlyOrCronJob verifies settle dispatches through deliverOnly or fire when the route mode changed.
func TestSettledGroupFollowsASwitchToDeliverOnlyOrCronJob(t *testing.T) {
	cfg, _, s := testService(t)
	ctx := t.Context()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	hook := &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo"}, Created: created}
	saveHook(t, cfg, hook)

	body := []byte(`{"repo":"x"}`)
	payload := map[string]any{"repo": "x"}

	entry1 := admitCoalesced(t, cfg, hook.Name, "1")
	arr1, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "1", entry1, 1, nil)
	if !ok {
		t.Fatal("prepare failed")
	}
	saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, DeliverOnly: true, Created: created})
	s.settled(arr1, 1, nil)

	got1, _ := journalOf(cfg).find(entry1)
	if got1.Status != statusFailed || got1.Code != http.StatusBadGateway || got1.Reason != "No delivery destination configured." {
		t.Errorf("DeliverOnly entry = %+v, want failed / 502 / \"No delivery destination configured.\"", got1)
	}

	saveHook(t, cfg, hook)
	entry2 := admitCoalesced(t, cfg, hook.Name, "2")
	arr2, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "2", entry2, 1, nil)
	if !ok {
		t.Fatal("prepare failed")
	}
	saveHook(t, cfg, &Hook{Name: "build", Unsigned: true, CronJob: "missing", Created: created})
	s.settled(arr2, 1, nil)

	got2, _ := journalOf(cfg).find(entry2)
	if got2.Status != statusFailed || got2.Code != http.StatusConflict || got2.Reason == "" {
		t.Errorf("CronJob entry = %+v, want failed / 409 / scheduler error", got2)
	}
}

// TestPrepareKeepsAScriptResultForTheSameScript verifies prepare reuses an earlier script payload only when the route still names that script.
func TestPrepareKeepsAScriptResultForTheSameScript(t *testing.T) {
	cfg, _, s := testService(t)
	ctx := t.Context()

	earlier := &arrival{
		hook:    &Hook{Name: "build", Script: "shape.sh"},
		payload: map[string]any{"shaped": "yes"},
	}
	rawBody := []byte(`{"raw":"orig"}`)
	rawPayload := map[string]any{"raw": "orig"}

	// Same script: keeps earlier shaped payload without executing any script file.
	arr, _, ok := s.prepare(ctx, cfg, &Hook{Name: "build", Script: "shape.sh", Prompt: "{shaped}"}, http.Header{}, rawBody, rawPayload, "push", "1", "e1", 1, earlier)
	if !ok || arr.prompt != "yes" {
		t.Fatalf("same script prepare = (%+v, ok=%v), want prompt \"yes\"", arr, ok)
	}

	// Changed script: tries to run the new script against raw payload and drops when missing.
	_, dropped, ok := s.prepare(ctx, cfg, &Hook{Name: "build", Script: "other.sh", Prompt: "{shaped}"}, http.Header{}, rawBody, rawPayload, "push", "2", "e2", 1, earlier)
	if ok || dropped.status != statusIgnored || dropped.reason == "" {
		t.Fatalf("changed script prepare = (ok=%v, dropped=%+v), want dropped with script error", ok, dropped)
	}

	// Script cleared: uses the raw payload instead of the earlier shaped payload.
	arr3, _, ok := s.prepare(ctx, cfg, &Hook{Name: "build", Script: "", Prompt: "{raw}"}, http.Header{}, rawBody, rawPayload, "push", "3", "e3", 1, earlier)
	if !ok || arr3.prompt != "orig" {
		t.Fatalf("cleared script prepare = (%+v, ok=%v), want prompt \"orig\"", arr3, ok)
	}
	if gotMap, _ := arr3.payload.(map[string]any); gotMap["raw"] != "orig" || gotMap["shaped"] != nil {
		t.Errorf("cleared script payload = %v, want raw payload only", arr3.payload)
	}
}

// TestATestEventNamesTheFirstEventTypeTheWebhookAccepts verifies that Test without an event type sends the first event type the webhook
// accepts, so a webhook that filters event types runs its test instead of ignoring it, and sends test to a webhook that accepts every
// event type.
func TestATestEventNamesTheFirstEventTypeTheWebhookAccepts(t *testing.T) {
	cfg, host, s := testService(t)
	drv := newFakeDriver()
	host.Register(drv)
	created := time.Now().UTC()
	saveHook(t, cfg, &Hook{Name: "releases", Secret: "secret-a", Scheme: hooksig.Generic, Events: []string{"release", "push"},
		Created: created})
	saveHook(t, cfg, &Hook{Name: "anything", Secret: "secret-b", Scheme: hooksig.Generic, Created: created})
	for name, want := range map[string]string{"releases": "release", "anything": "test"} {
		tested, err := service{hooks: s}.Test(t.Context(), &webhooksv1.TestRequest{Name: name})
		if err != nil || tested.GetStatus() != http.StatusAccepted {
			t.Fatalf("testing %s = %+v, %v, want the test event accepted", name, tested, err)
		}
		drv.wait(t)
		events, err := s.Events(cfg, name)
		if err != nil || len(events) == 0 || events[0].Event != want {
			t.Errorf("the test of %s was journaled as %+v, %v, want event type %s", name, events, err, want)
		}
	}
}

// TestTakeStillCoalescesFiresAndDelivers verifies take coalesces count-1 agent routes, skips coalescing for count > 1, and never coalesces
// CronJob or DeliverOnly routes.
func TestTakeStillCoalescesFiresAndDelivers(t *testing.T) {
	cfg, host, s := testService(t)
	drv := newFakeDriver()
	host.Register(drv)
	ctx := t.Context()

	body := []byte(`{"repo":"x"}`)
	payload := map[string]any{"repo": "x"}
	coalescing := &Hook{Name: "build", Unsigned: true, Coalesce: &Coalesce{Key: "repo", Window: 60}}

	res1 := s.take(ctx, cfg, coalescing, http.Header{}, body, payload, "push", "1", "e1", 1)
	if res1.status != statusCoalesced || res1.code != http.StatusAccepted {
		t.Fatalf("take(count=1) = %+v, want coalesced / 202", res1)
	}
	s.groups.mu.Lock()
	groupCount := len(s.groups.groups)
	s.groups.mu.Unlock()
	if groupCount != 1 {
		t.Fatalf("pending groups = %d, want 1", groupCount)
	}

	res2 := s.take(ctx, cfg, coalescing, http.Header{}, body, payload, "push", "2", "e2", 2)
	if res2.status != statusAccepted || res2.run == "" {
		t.Fatalf("take(count=2) = %+v, want accepted run without coalescing", res2)
	}
	drv.wait(t)

	cronHook := &Hook{Name: "cron", Unsigned: true, CronJob: "missing", Coalesce: &Coalesce{Key: "repo", Window: 60}}
	res3 := s.take(ctx, cfg, cronHook, http.Header{}, body, payload, "push", "3", "e3", 1)
	if res3.status != statusFailed || res3.code != http.StatusConflict {
		t.Fatalf("take(CronJob) = %+v, want failed / 409 (never coalesced)", res3)
	}

	deliverHook := &Hook{Name: "relay", Unsigned: true, DeliverOnly: true, Coalesce: &Coalesce{Key: "repo", Window: 60}}
	res4 := s.take(ctx, cfg, deliverHook, http.Header{}, body, payload, "push", "4", "e4", 1)
	if res4.status != statusFailed || res4.code != http.StatusBadGateway {
		t.Fatalf("take(DeliverOnly) = %+v, want failed / 502 (never coalesced)", res4)
	}
}

// TestCoalescerStopWaitsOnlyForTargetProfileAndIsRaceFree verifies stop waits only for the named profile and never panics or races under
// concurrent settles.
func TestCoalescerStopWaitsOnlyForTargetProfileAndIsRaceFree(t *testing.T) {
	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var onceA sync.Once
	c := newCoalescer(func(group *pending) {
		if group.event.profile == "A" {
			onceA.Do(func() { close(enteredA) })
			<-releaseA
		}
	})
	t.Cleanup(func() { c.stop("", func(*arrival, []string) {}) })

	hook := &Hook{Name: "build", Coalesce: &Coalesce{Key: "k", Window: 0.005, MaxWait: 1}}
	arrA := &arrival{profile: "A", hook: hook, payload: map[string]any{"k": "1"}, entry: "a1"}
	if !c.add(arrA) {
		t.Fatal("add(A) returned false")
	}
	select {
	case <-enteredA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for profile A settle to start")
	}

	// Stopping profile B returns immediately while profile A is still blocked in settle.
	stopB := make(chan struct{})
	go func() {
		c.stop("B", func(*arrival, []string) {})
		close(stopB)
	}()
	select {
	case <-stopB:
	case <-time.After(2 * time.Second):
		close(releaseA)
		t.Fatal("stop(B) blocked behind profile A's settle")
	}

	// Stopping profile A waits until its in-flight settle finishes.
	stopA := make(chan struct{})
	go func() {
		c.stop("A", func(*arrival, []string) {})
		close(stopA)
	}()
	select {
	case <-stopA:
		t.Fatal("stop(A) returned before profile A's settle finished")
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseA)
	select {
	case <-stopA:
	case <-time.After(5 * time.Second):
		t.Fatal("stop(A) did not return after profile A's settle was released")
	}

	// Concurrent settles for B alongside repeated stop("A") calls must never panic or race.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 80 {
			c.stop("A", func(*arrival, []string) {})
		}
	}()
	fastHook := &Hook{Name: "build", Coalesce: &Coalesce{Key: "k", Window: 0.001, MaxWait: 1}}
	for i := range 80 {
		c.add(&arrival{profile: "B", hook: fastHook, payload: map[string]any{"k": strconv.Itoa(i)}, entry: "b" + strconv.Itoa(i)})
	}
	<-done
	c.stop("B", func(*arrival, []string) {})
}

// TestCoalescedGroupRetriesOnTransientRouteLoadFailure verifies a transient store read failure retries and settles once routes recover,
// and fails the group only after coalesce_max_wait expires.
func TestCoalescedGroupRetriesOnTransientRouteLoadFailure(t *testing.T) {
	t.Run("recovers on retry", func(t *testing.T) {
		cfg, host, s := testService(t)
		drv := newFakeDriver()
		host.Register(drv)
		ctx := t.Context()

		created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		hook := &Hook{
			Name:     "build",
			Unsigned: true,
			Coalesce: &Coalesce{Key: "repo", Window: 0.005, MaxWait: 0.5},
			Prompt:   "built {repo}",
			Created:  created,
		}
		saveHook(t, cfg, hook)
		validStore, err := os.ReadFile(storeOf(cfg).path())
		if err != nil {
			t.Fatal(err)
		}

		entry := admitCoalesced(t, cfg, hook.Name, "retry-1")
		body := []byte(`{"repo":"x"}`)
		payload := map[string]any{"repo": "x"}
		arr, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "retry-1", entry, 1, nil)
		if !ok {
			t.Fatal("prepare failed")
		}

		// Corrupt hooks.json so the first settle attempt fails to load routes.
		if err := fsx.Replace(storeOf(cfg).path(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		key, ok := groupKey(hook.Coalesce.Key, arr)
		if !ok {
			t.Fatal("groupKey returned false")
		}
		if !s.groups.add(arr) {
			t.Fatal("groups.add returned false")
		}

		// Wait until the first settle fails and re-queues the group for retry.
		deadline := time.Now().Add(5 * time.Second)
		requeued := false
		for time.Now().Before(deadline) {
			s.groups.mu.Lock()
			g := s.groups.groups[key]
			requeued = g != nil && g.retries >= 1
			s.groups.mu.Unlock()
			if requeued {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !requeued {
			t.Fatal("coalesced group was not re-queued after transient store error")
		}

		// Atomically restore hooks.json so the retry settles and dispatches the run.
		if err := fsx.Replace(storeOf(cfg).path(), validStore, 0o600); err != nil {
			t.Fatal(err)
		}

		req := drv.wait(t)
		if !strings.Contains(req.Text, "built x") {
			t.Fatalf("retried request text = %q, want built x", req.Text)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got, found := journalOf(cfg).find(entry); found && got.Status == statusAccepted && got.Run != "" {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		got, _ := journalOf(cfg).find(entry)
		t.Fatalf("journal after successful retry = %+v, want accepted with run ID", got)
	})

	t.Run("fails after max wait deadline", func(t *testing.T) {
		cfg, _, s := testService(t)
		ctx := t.Context()

		created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		hook := &Hook{
			Name:     "build",
			Unsigned: true,
			Coalesce: &Coalesce{Key: "repo", Window: 0.005, MaxWait: 0.03},
			Created:  created,
		}
		saveHook(t, cfg, hook)

		entry := admitCoalesced(t, cfg, hook.Name, "retry-fail")
		body := []byte(`{"repo":"x"}`)
		payload := map[string]any{"repo": "x"}
		arr, _, ok := s.prepare(ctx, cfg, hook, http.Header{}, body, payload, "push", "retry-fail", entry, 1, nil)
		if !ok {
			t.Fatal("prepare failed")
		}
		if err := os.WriteFile(storeOf(cfg).path(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !s.groups.add(arr) {
			t.Fatal("groups.add returned false")
		}

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got, found := journalOf(cfg).find(entry); found && got.Status == statusFailed {
				if got.Reason != "Failed to load webhooks before coalesced events ran." {
					t.Fatalf("failed reason = %q", got.Reason)
				}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		got, _ := journalOf(cfg).find(entry)
		t.Fatalf("journal after retry deadline = %+v, want failed", got)
	})
}

// TestPausedWebhookQueueEnforcesCountAndByteLimits verifies held_most and held_bytes refuse excess paused events with 503 without writing.
func TestPausedWebhookQueueEnforcesCountAndByteLimits(t *testing.T) {
	cfg, _, s := testService(t)
	s.bound = "127.0.0.1:8080"
	s.Pausing(func(string) bool { return true })
	ctx := t.Context()

	hook := &Hook{Name: "build", Unsigned: true}
	saveHook(t, cfg, hook)

	if err := cfg.Set(webhooksconfig.HeldMost, 2); err != nil {
		t.Fatal(err)
	}
	post := func(id string, body []byte) (int, map[string]any) {
		h := http.Header{}
		h.Set(icebathDelivery, id)
		return s.receive(ctx, cfg, hook.Name, h, body)
	}

	for _, id := range []string{"d1", "d2"} {
		if code, reply := post(id, []byte(`{"ok":true}`)); code != http.StatusAccepted || reply["status"] != statusHeld {
			t.Fatalf("post(%s) = (%d, %v), want 202 held", id, code, reply)
		}
	}
	code, reply := post("d3", []byte(`{"ok":true}`))
	if code != http.StatusServiceUnavailable || reply["status"] != statusRefused || reply["reason"] != errHeldFull.Error() {
		t.Fatalf("third paused event = (%d, %v), want 503 refused with %q", code, reply, errHeldFull.Error())
	}
	if got := s.Held(cfg); got != 2 {
		t.Fatalf("Held() after refused third event = %d, want 2", got)
	}
	events, err := s.Events(cfg, hook.Name)
	if err != nil || len(events) != 3 || events[0].Status != statusRefused || events[0].Code != http.StatusServiceUnavailable ||
		events[0].Reason != errHeldFull.Error() {
		t.Fatalf("journal after queue full = %+v, err=%v", events, err)
	}

	// Byte budget refuses a single event that exceeds held_bytes without writing a file.
	if err := os.RemoveAll(heldFolder(cfg)); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(webhooksconfig.HeldMost, 100); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(webhooksconfig.HeldBytes, int64(1024)); err != nil {
		t.Fatal(err)
	}
	big := []byte(`{"pad":"` + strings.Repeat("a", 2048) + `"}`)
	code, reply = post("d4", big)
	if code != http.StatusServiceUnavailable || reply["status"] != statusRefused || reply["reason"] != errHeldFull.Error() {
		t.Fatalf("oversized paused event = (%d, %v), want 503 refused", code, reply)
	}
	if got := s.Held(cfg); got != 0 {
		t.Fatalf("Held() after byte-limit refusal = %d, want 0", got)
	}
}

// TestNamesAndPlaceholdersFollowTheirShapes verifies the webhook name shape and that fill and unfilled read only {dotted.field}
// placeholders, keeping unknown fields as written.
func TestNamesAndPlaceholdersFollowTheirShapes(t *testing.T) {
	for name, want := range map[string]bool{"deploys": true, "a": true, "9_build-x": true, "": false, "-deploys": false, "_x": false,
		"Deploys": false, "a b": false, "a.b": false, "a/b": false, "deploys\n": false} {
		if got := namePattern().MatchString(name); got != want {
			t.Errorf("namePattern matches %q = %v, want %v", name, got, want)
		}
	}
	payload := map[string]any{"repo": map[string]any{"name": "web"}, "gone": nil, "n": 3}
	if got, want := fill("{event_type} on {repo.name} n={n} gone={gone} {missing.x} {not a field}", payload, "push", "null"),
		"push on web n=3 gone=null {missing.x} {not a field}"; got != want {
		t.Errorf("fill = %q, want %q", got, want)
	}
	if !unfilled("hello {missing.x}") || unfilled("hello {not a field}") || unfilled("{}") {
		t.Errorf("unfilled read a placeholder wrongly")
	}
}
