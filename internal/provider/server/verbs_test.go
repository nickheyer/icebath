package server

import (
	"context"
	"strings"
	"testing"

	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// TestVerbsChangeProvidersThroughTheService verifies the verbs /providers takes: adding a provider, connecting a key to it and refusing a
// way that is neither a key nor a variable, turning it off and on, setting and clearing the timeouts of a model, and changing and
// clearing limits field by field, keeping the fields not named.
func TestVerbsChangeProvidersThroughTheService(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := context.Background()
	verbs := NewVerbs(s)

	said, err := verbs.Add(ctx, "default", "acme", listing(t))
	if err != nil || !strings.HasPrefix(said, "Added Acme as acme.") {
		t.Fatalf("Add = (%q, %v), want acme added", said, err)
	}
	if said, err = verbs.Connect(ctx, "default", "acme", "key", "sk-typed"); err != nil || !strings.Contains(said, "Connected account") {
		t.Fatalf("Connect = (%q, %v), want the key connected", said, err)
	}
	if _, err := verbs.Connect(ctx, "default", "acme", "token", "sk"); err == nil || !strings.Contains(err.Error(), "key <key> or env <variable>") {
		t.Fatalf("Connect with an unknown way err = %v, want it refused", err)
	}
	if instance, _ := s.providers.Instance(cfg.In("default"), "acme"); len(instance.Accounts) != 1 {
		t.Fatalf("accounts after connecting = %v, want one", instance.Accounts)
	}
	if said, err = verbs.Enable(ctx, "default", "acme", false); err != nil || !strings.Contains(said, "is disabled") {
		t.Fatalf("Enable(off) = (%q, %v), want acme turned off", said, err)
	}
	if instance, _ := s.providers.Instance(cfg.In("default"), "acme"); !instance.Disabled {
		t.Fatal("acme after it was turned off is still enabled")
	}
	if said, err = verbs.Enable(ctx, "default", "acme", true); err != nil || !strings.Contains(said, "now enabled") {
		t.Fatalf("Enable(on) = (%q, %v), want acme turned on again", said, err)
	}

	if said, err = verbs.Timeouts(ctx, "default", "acme", "a1", 90, 30); err != nil || !strings.Contains(said, "90 seconds") {
		t.Fatalf("Timeouts = (%q, %v), want the timeouts set", said, err)
	}
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if got := listed.GetProviders()[0].GetModelTimeouts()["a1"]; got.GetTimeoutSeconds() != 90 || got.GetStaleTimeoutSeconds() != 30 {
		t.Fatalf("timeouts of a1 = %v, want 90 and 30 seconds", got)
	}
	if _, err := verbs.ClearTimeouts(ctx, "default", "acme", "a1"); err != nil {
		t.Fatal(err)
	}

	if said, err = verbs.Limits(ctx, "default", "acme", "a1", map[string]string{"tools": "on", "context_window": "4096"}); err != nil ||
		!strings.Contains(said, "Context size") {
		t.Fatalf("Limits = (%q, %v), want the fields changed", said, err)
	}
	if _, err := verbs.Limits(ctx, "default", "acme", "a1", map[string]string{"system_role": "developer"}); err != nil {
		t.Fatal(err)
	}
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(limits.GetLimits()) != 1 {
		t.Fatalf("limits = %v, want one for a1", limits.GetLimits())
	}
	if got := limits.GetLimits()[0]; !got.GetTools() || got.GetContextWindow() != 4096 || got.GetSystemRole() != "developer" {
		t.Fatalf("limit of a1 = %v, want tools on, 4096 tokens and the developer role kept together", got)
	}
	for _, bad := range []map[string]string{{"tools": "maybe"}, {"system_role": "user"}, {"colour": "red"}, {}} {
		if _, err := verbs.Limits(ctx, "default", "acme", "a1", bad); err == nil {
			t.Errorf("Limits(%v) changed something, want it refused", bad)
		}
	}
	if _, err := verbs.Limits(ctx, "default", "acme", "a1", map[string]string{"tools": "auto"}); err != nil {
		t.Fatal(err)
	}
	if limits, _ = s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"}); limits.GetLimits()[0].Tools != nil {
		t.Fatalf("tools after auto = %v, want it read from the provider again", limits.GetLimits()[0])
	}
	if _, err := verbs.ClearLimits(ctx, "default", "acme", "a1"); err != nil {
		t.Fatal(err)
	}
	if limits, _ = s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"}); len(limits.GetLimits()) != 0 {
		t.Fatalf("limits after clearing = %v, want none", limits.GetLimits())
	}
}
