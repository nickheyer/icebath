package provider_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// failingFollower fails every change it is told of, as a follower whose store failed on one of its records does.
type failingFollower struct{}

func (failingFollower) Specs() []provider.Spec { return nil }

func (failingFollower) Follow(context.Context, *config.Config, provider.Change) ([]string, error) {
	return []string{"half"}, errors.New("disk I/O error")
}

// A follower that fails on a change never keeps the followers after it from following the change: each is told of it, and the failure is
// reported with what every follower did.
func TestAFailingFollowerLeavesTheOthersToFollow(t *testing.T) {
	cfg, p, path := naming(t)
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    title: Work\n")
	after := &recordFollower{}
	p.Register(failingFollower{})
	p.Register(after)
	_, err := p.Remove(context.Background(), cfg, "acme")
	if err == nil || !strings.Contains(err.Error(), "disk I/O error") {
		t.Fatalf("Remove with a failing follower = %v, want the failure reported", err)
	}
	if len(after.seen) != 1 || after.seen[0].Provider != "acme" || after.seen[0].To != "" {
		t.Fatalf("the follower after the failing one was told %+v, want the removal of acme", after.seen)
	}
}

// A table among a session's settings, such as the mixtures a session keeps as they were when it began, has each entry's fields followed
// as the profile's own table is: a renamed provider renamed in a provider field, beside a model, in a list and in the keys of a map; a
// removed provider taking an entry whose required field it cleared away, and leaving the other entries without it. The session's own
// copy changes, never the map it was read from.
func TestCarryFollowsTheEntriesOfASessionsTable(t *testing.T) {
	cfg, _, _ := naming(t)
	cfg.Register(config.Sections{{Key: "mixes", Title: "Mixes", Settings: []config.Setting{
		{Key: "mixes.saved", Title: "Saved", Default: map[string]any{}, Entry: &config.Entry{Noun: "mix", Fields: []config.Setting{
			{Key: "model", Title: "Model", Default: "", Picks: providerconfig.PickModel, Need: true},
			{Key: "provider", Title: "Provider", Default: "", Picks: providerconfig.PickProvider},
			{Key: "advisers", Title: "Advisers", Default: []string{}, Picks: providerconfig.PickModel, Entry: &config.Entry{Noun: "adviser"}},
			{Key: "weights", Title: "Weights", Default: map[string]any{}, Picks: providerconfig.PickModel},
		}}},
	}}})
	entry := func(model, named string, advisers []any, weights map[string]any) map[string]any {
		return map[string]any{"model": model, "provider": named, "advisers": advisers, "weights": weights}
	}
	values := map[string]any{"mixes.saved": map[string]any{
		"one": entry("b2", "beta", []any{"beta:b1", "acme:a1"}, map[string]any{"beta:b1": 2.0}),
		"two": entry("a2", "acme", []any{"beta:b1"}, map[string]any{"beta:b1": 1.0, "acme:a1": 3.0}),
	}}
	renamed, moved := provider.Carry(cfg, values, provider.Change{Provider: "beta", To: "gamma"})
	if !moved {
		t.Fatal("Carry did not follow the rename into the table")
	}
	table := renamed["mixes.saved"].(map[string]any)
	one, two := table["one"].(map[string]any), table["two"].(map[string]any)
	if one["provider"] != "gamma" || !slices.Equal(one["advisers"].([]any), []any{"gamma:b1", "acme:a1"}) ||
		one["weights"].(map[string]any)["gamma:b1"] != 2.0 || len(one["weights"].(map[string]any)) != 1 ||
		!slices.Equal(two["advisers"].([]any), []any{"gamma:b1"}) || two["weights"].(map[string]any)["gamma:b1"] != 1.0 {
		t.Fatalf("after beta became gamma the table holds %v", table)
	}
	if values["mixes.saved"].(map[string]any)["one"].(map[string]any)["provider"] != "beta" {
		t.Fatal("the table the session was read with was changed in place")
	}
	removed, moved := provider.Carry(cfg, values, provider.Change{Provider: "beta"})
	if !moved {
		t.Fatal("Carry did not follow the removal into the table")
	}
	table = removed["mixes.saved"].(map[string]any)
	two, _ = table["two"].(map[string]any)
	if _, held := table["one"]; held || len(two["advisers"].([]any)) != 0 || len(two["weights"].(map[string]any)) != 1 {
		t.Fatalf("after beta was removed the table holds %v, want one gone and two without beta", table)
	}
	if _, moved := provider.Carry(cfg, values, provider.Change{Provider: "delta", To: "epsilon"}); moved {
		t.Fatal("Carry reported a change of a provider the table never names")
	}
}
