package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// followRig is a session switched to model b2 on beta, a second provider of the profile beside acme, whose default model is a1.
func followRig(t *testing.T) *windowRig {
	t.Helper()
	w := newWindowRig(t)
	settings := w.cfg.In("default")
	if _, err := w.a.providers.Add(settings, "acme", "beta", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.providers.Connect(settings, "beta", "", "", "", map[string]any{providerconfig.APIKeyField: "key-beta"}); err != nil {
		t.Fatal(err)
	}
	if err := w.store.SetModel(t.Context(), w.id, sessions.Route{Model: "b2", Provider: "beta"}); err != nil {
		t.Fatal(err)
	}
	return w
}

// storedRoute returns the provider and model a run loaded from the session's stored record routes by (storedPick, as take reads it),
// empty when the record holds no pick, and the provider the record says the session last ran on.
func storedRoute(t *testing.T, w *windowRig) (named, model, billed string) {
	t.Helper()
	return storedRouteOf(t, w, w.id)
}

// storedRouteOf is storedRoute for the stored session id.
func storedRouteOf(t *testing.T, w *windowRig, id string) (named, model, billed string) {
	t.Helper()
	record, err := w.store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if picked, route, ok := storedPick(record); ok {
		model = picked
		if route.Provider != nil {
			named = *route.Provider
		}
	}
	return named, model, record.GetProvider()
}

// statusModel returns the Model line of the session's /status.
func statusModel(t *testing.T, w *windowRig) string {
	t.Helper()
	said, err := w.a.Status(w.id, true)
	if err != nil {
		t.Fatalf("Status = %v", err)
	}
	for _, line := range strings.Split(said, "\n") {
		if strings.HasPrefix(line, "- **Model**") {
			return line
		}
	}
	t.Fatalf("/status names no model: %q", said)
	return ""
}

// routesBy fails the test unless the run routes by named and model, in memory and through the provider it resolves to.
func routesBy(t *testing.T, w *windowRig, r *run, named, model, when string) {
	t.Helper()
	r.mu.Lock()
	ownNamed, ownModel := r.provider, r.model
	r.mu.Unlock()
	if ownNamed != named || ownModel != model {
		t.Fatalf("%s the session routes by %q/%q, want %q/%q", when, ownNamed, ownModel, named, model)
	}
	_, route, err := w.a.routeBy(r, w.a.settings(r), w.a.viewing(r))
	if err != nil {
		t.Fatalf("%s the session's route does not resolve: %v", when, err)
	}
	if want := model; want != "" && route.Model != want || named != "" && route.Provider != named {
		t.Fatalf("%s the session resolves to %s/%s, want %s/%s", when, route.Provider, route.Model, named, model)
	}
}

// A provider renamed while a session nobody runs here has picked it is renamed in the session's record too: the next load routes to the
// provider under its new name, and /status reads the session as it will run, never a provider the profile no longer has.
func TestARenamedProviderIsRenamedInAStoredSession(t *testing.T) {
	ctx := t.Context()
	w := followRig(t)
	if err := w.a.providers.Rekey(ctx, w.cfg.In("default"), "beta", "gamma"); err != nil {
		t.Fatal(err)
	}
	if named, model, billed := storedRoute(t, w); named != "gamma" || model != "b2" || billed != "gamma" {
		t.Fatalf("after beta became gamma the stored session picks %q/%q and last ran on %q, want gamma/b2 on gamma", named, model,
			billed)
	}
	if line := statusModel(t, w); !strings.Contains(line, "`b2`") || strings.Contains(line, "no provider") {
		t.Fatalf("/status of the stored session after the rename says %q, want b2 on the renamed provider", line)
	}
	if w.a.here(w.id) != nil {
		t.Fatal("/status loaded the session")
	}
	routesBy(t, w, w.run(t), "gamma", "b2", "loaded after the rename")
}

// A provider renamed while a session that picked it runs here is renamed in the run and in its record alike, so the session keeps the
// provider once it is let go and loaded again.
func TestARenamedProviderIsRenamedInALoadedSessionsRecord(t *testing.T) {
	ctx := t.Context()
	w := followRig(t)
	r := w.run(t)
	routesBy(t, w, r, "beta", "b2", "before the rename")
	if err := w.a.providers.Rekey(ctx, w.cfg.In("default"), "beta", "gamma"); err != nil {
		t.Fatal(err)
	}
	routesBy(t, w, r, "gamma", "b2", "running through the rename")
	if named, model, billed := storedRoute(t, w); named != "gamma" || model != "b2" || billed != "gamma" {
		t.Fatalf("after beta became gamma the running session's record picks %q/%q and last ran on %q, want gamma/b2 on gamma", named,
			model, billed)
	}
	w.a.close(r, "")
	if line := statusModel(t, w); !strings.Contains(line, "`b2`") || strings.Contains(line, "no provider") {
		t.Fatalf("/status of the let-go session after the rename says %q, want b2 on the renamed provider", line)
	}
	routesBy(t, w, w.run(t), "gamma", "b2", "loaded again after the rename")
}

// A provider removed while a session nobody runs here has picked it leaves the session with no pick, as a running session is left
// (Follow): the next load and /status fall back to the profile's provider and model. The provider the session last ran on stays as
// it was, since nothing routes by it once the pick is gone and the spending recorded under it is history.
func TestARemovedProviderDropsAStoredSessionsPick(t *testing.T) {
	ctx := t.Context()
	w := followRig(t)
	if _, err := w.a.providers.Remove(ctx, w.cfg.In("default"), "beta"); err != nil {
		t.Fatal(err)
	}
	if named, model, billed := storedRoute(t, w); named != "" || model != "" || billed != "beta" {
		t.Fatalf("after beta was removed the stored session picks %q/%q and last ran on %q, want no pick, last run on beta", named,
			model, billed)
	}
	if line := statusModel(t, w); !strings.Contains(line, "`a1`") {
		t.Fatalf("/status of the stored session after the removal says %q, want the profile's a1", line)
	}
	routesBy(t, w, w.run(t), "", "", "loaded after the removal")
}

// A provider removed while a session that picked it runs here leaves the run and its record alike with no pick, so the session falls
// back to the profile's provider once it is let go and loaded again, as it did while it ran.
func TestARemovedProviderDropsALoadedSessionsPick(t *testing.T) {
	ctx := t.Context()
	w := followRig(t)
	r := w.run(t)
	if _, err := w.a.providers.Remove(ctx, w.cfg.In("default"), "beta"); err != nil {
		t.Fatal(err)
	}
	routesBy(t, w, r, "", "", "running through the removal")
	if named, model, _ := storedRoute(t, w); named != "" || model != "" {
		t.Fatalf("after beta was removed the running session's record picks %q/%q, want no pick", named, model)
	}
	w.a.close(r, "")
	if line := statusModel(t, w); !strings.Contains(line, "`a1`") {
		t.Fatalf("/status of the let-go session after the removal says %q, want the profile's a1", line)
	}
	routesBy(t, w, w.run(t), "", "", "loaded again after the removal")
}

// A session that continued after compression is loaded from the last segment of its chain, so that is the record a change of
// provider is followed in, also when it is asked for by an earlier segment. The earlier segment stays unchanged.
func TestAProviderChangeIsFollowedAtTheTipOfACompressedSession(t *testing.T) {
	ctx := t.Context()
	w := followRig(t)
	// Only the process that owns a session continues it.
	if err := w.store.Own(ctx, w.id); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err := w.store.TranscriptMark(ctx, w.id)
	if err != nil {
		t.Fatal(err)
	}
	child, err := w.store.Continue(ctx, w.id, revision, &sessionsv1.Session{}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	tip := child.GetId()
	if named, model, billed := storedRouteOf(t, w, tip); named != "beta" || model != "b2" || billed != "beta" {
		t.Fatalf("the continuation picks %q/%q and last ran on %q, want the pick it continued, beta/b2 on beta", named, model, billed)
	}
	if err := w.a.providers.Rekey(ctx, w.cfg.In("default"), "beta", "gamma"); err != nil {
		t.Fatal(err)
	}
	if named, model, billed := storedRouteOf(t, w, tip); named != "gamma" || model != "b2" || billed != "gamma" {
		t.Fatalf("after beta became gamma the continuation picks %q/%q and last ran on %q, want gamma/b2 on gamma", named, model, billed)
	}
	// Asked for by the first segment, the removal of the provider is followed in the continuation too.
	moved, err := followRoute(ctx, w.store, w.id, provider.Change{Provider: "gamma"})
	if err != nil || !moved {
		t.Fatalf("followRoute by the first segment = (%v, %v), want the continuation changed", moved, err)
	}
	if named, model, _ := storedRouteOf(t, w, tip); named != "" || model != "" {
		t.Fatalf("after gamma was removed the continuation picks %q/%q, want no pick", named, model)
	}
	if named, model, billed := storedRouteOf(t, w, w.id); named != "beta" || model != "b2" || billed != "beta" {
		t.Fatalf("the first segment picks %q/%q and last ran on %q after the changes, want it as it was, beta/b2 on beta", named, model,
			billed)
	}
}

// followedRoute changes a record only where it names the provider that changed, keeps every other field of what it rewrites, and
// changes nothing for an account.
func TestFollowedRouteChangesOnlyWhatNamesTheProvider(t *testing.T) {
	record := &sessionsv1.Session{Provider: "beta", Model: "b2", ModelConfig: `{"_route":{"model":"b2","provider":"beta","base_url":"",` +
		`"api_mode":"chat"},"_model_lock":{"model":"b2","provider":"beta","model_options":{"effort":"high"},"confirmed":true,` +
		`"updated_at":12.5},"provider":"beta","_seats":{"beta":"main"}}`}
	if patch, billed := followedRoute(record, provider.Change{Provider: "beta", Account: "main", To: "spare"}); patch != nil || billed != nil {
		t.Fatalf("an account change changed the route: %v %v", patch, billed)
	}
	if patch, billed := followedRoute(record, provider.Change{Provider: "other", To: "else"}); patch != nil || billed != nil {
		t.Fatalf("a change of another provider changed the route: %v %v", patch, billed)
	}
	patch, billed := followedRoute(record, provider.Change{Provider: "beta", To: "gamma"})
	if billed == nil || *billed != "gamma" || patch["provider"] != "gamma" || len(patch) != 3 {
		t.Fatalf("rename patch = %v, billed %v, want the chosen route, the model lock, the route the settings give and the provider "+
			"last run on renamed", patch, billed)
	}
	for key, want := range map[string]string{
		sessions.ChosenRouteKey: `{"api_mode":"chat","base_url":"","model":"b2","provider":"gamma"}`,
		sessions.ModelLockKey:   `{"confirmed":true,"model":"b2","model_options":{"effort":"high"},"provider":"gamma","updated_at":12.5}`,
	} {
		if got, _ := patch[key].(json.RawMessage); string(got) != want {
			t.Fatalf("renamed %s = %s, want %s", key, got, want)
		}
	}
	// A removal takes the pick away only when it routes to the removed provider.
	if patch, billed := followedRoute(record, provider.Change{Provider: "beta"}); billed != nil || len(patch) != 2 ||
		patch[sessions.ChosenRouteKey] != nil || patch[sessions.ModelLockKey] != nil {
		t.Fatalf("removal patch = %v, billed %v, want the chosen route and the model lock removed and the provider last run on kept",
			patch, billed)
	}
	elsewhere := &sessionsv1.Session{Provider: "beta", Model: "b2", ModelConfig: `{"_route":{"model":"c1","provider":"other"}}`}
	if patch, billed := followedRoute(elsewhere, provider.Change{Provider: "beta"}); patch != nil || billed != nil {
		t.Fatalf("a removal of a provider the pick does not route to changed it: %v %v", patch, billed)
	}
	// A confirmed model lock without a chosen route routes by the provider the session last ran on.
	locked := &sessionsv1.Session{Provider: "beta", Model: "b2", ModelConfig: `{"_model_lock":{"model":"b2","confirmed":true}}`}
	if patch, _ := followedRoute(locked, provider.Change{Provider: "beta"}); len(patch) != 1 || patch[sessions.ModelLockKey] != nil {
		t.Fatalf("removal patch for a lock routing by the provider last run on = %v, want the lock removed", patch)
	}
	if patch, billed := followedRoute(locked, provider.Change{Provider: "beta", To: "gamma"}); patch != nil || billed == nil ||
		*billed != "gamma" {
		t.Fatalf("rename for a lock routing by the provider last run on = %v, %v, want that provider renamed", patch, billed)
	}
}
