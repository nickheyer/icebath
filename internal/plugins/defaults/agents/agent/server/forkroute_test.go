package server

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// A session nobody runs here whose stored pick names a provider the profile no longer has is read as a run loaded from its record
// reads it: /status says the session's provider is gone, as the next reply would find, rather than naming the profile's model.
func TestAReadOnlyStatusOfAPickWhoseProviderIsGone(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	if err := w.store.SetModel(ctx, w.id, sessions.Route{Model: "a2", Provider: "gone"}); err != nil {
		t.Fatal(err)
	}
	read, err := w.a.Status(w.id, true)
	if err != nil {
		t.Fatalf("Status of the stored session = %v", err)
	}
	if w.a.here(w.id) != nil {
		t.Fatal("reading /status loaded the session")
	}
	line := func(said string) string {
		for _, line := range strings.Split(said, "\n") {
			if strings.HasPrefix(line, "- **Model**") {
				return line
			}
		}
		return ""
	}
	if got := line(read); !strings.Contains(got, "no provider gone") {
		t.Fatalf("/status of a stored session whose provider is gone says %q, want that the provider is gone", got)
	}
	r := w.run(t)
	loaded, err := w.a.Status(r.sessionID(), true)
	if err != nil {
		t.Fatalf("Status of the loaded session = %v", err)
	}
	if line(loaded) != line(read) {
		t.Fatalf("/status of the loaded session says %q, of the stored one %q, want the same", line(loaded), line(read))
	}
}

// An extension's fork of a session makes its helper calls as the session does now: with the model the session chose, and, once the
// provider it chose is removed and the session stops routing by that choice, without it, though the session's record still names it.
func TestAForkRoutesAsItsSessionDoesNow(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	if err := w.store.SetModel(ctx, w.id, sessions.Route{Model: "a2", Provider: "acme"}); err != nil {
		t.Fatal(err)
	}
	r := w.run(t)
	settings := w.a.settings(r)
	main := provider.Route{Provider: "acme", Model: "a2"}
	same := func(when string) {
		t.Helper()
		fr := w.a.forkRun(r, "test")
		r.mu.Lock()
		named, model := r.provider, r.model
		r.mu.Unlock()
		fr.mu.Lock()
		forkNamed, forkModel := fr.provider, fr.model
		fr.mu.Unlock()
		if forkNamed != named || forkModel != model {
			t.Fatalf("%s the fork routes by %q/%q, want the session's %q/%q", when, forkNamed, forkModel, named, model)
		}
		if own, forked := w.a.helpers(r, settings, main).Chosen, w.a.helpers(fr, settings, main).Chosen; own != forked {
			t.Fatalf("%s the fork's helper calls take the provider as chosen = %v, the session's %v", when, forked, own)
		}
	}
	same("while the session uses the model it chose")
	r.mu.Lock()
	chose := r.provider
	r.mu.Unlock()
	if chose != "acme" {
		t.Fatalf("the session loaded from its record routes by provider %q, want acme", chose)
	}
	// The provider the session chose is removed, and the running session follows.
	if _, err := w.a.Follow(ctx, w.cfg.In("default"), provider.Change{Provider: "acme"}); err != nil {
		t.Fatal(err)
	}
	same("after the provider the session chose was removed")
}
