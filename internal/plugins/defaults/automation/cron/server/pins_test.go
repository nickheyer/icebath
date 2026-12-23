package server

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// pinnedJobs keeps jobs pinned as given, by ID, in the profile of cfg, and a delay on the provider held and one on acme.
func pinnedJobs(t *testing.T, cfg *config.Config, held string, pins map[string][2]string) {
	t.Helper()
	store := storeOf(cfg)
	err := store.Change(t.Context(), func(jobs []*Job) ([]*Job, error) {
		for _, id := range slices.Sorted(maps.Keys(pins)) {
			jobs = append(jobs, &Job{ID: id, Name: id, Prompt: "check the weather", Provider: pins[id][0], Model: pins[id][1], Enabled: true})
		}
		return jobs, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.changeHolds(t.Context(), func(book *outages.Book) error {
		for _, named := range []string{held, "acme"} {
			book.Holds = append(book.Holds, &outages.Hold{Provider: named, Until: time.Now().Add(time.Hour), Since: time.Now()})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// jobPins returns each job's provider and model pin by ID, and the providers the delays are on.
func jobPins(t *testing.T, cfg *config.Config) (map[string][2]string, []string) {
	t.Helper()
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][2]string{}
	for _, job := range jobs {
		out[job.ID] = [2]string{job.Provider, job.Model}
	}
	var delayed []string
	for _, hold := range (JobPins{}).holds(cfg).Holds {
		delayed = append(delayed, hold.Provider)
	}
	return out, delayed
}

// A job pinned to a provider the profile renames is pinned to it under its new name, and the delay its rate limit put on jobs stays on
// it. One pinned to a provider the profile removes is unpinned, model and provider both, and the delay goes. A job pinned to another
// provider, or to a model alone, is left as it is, and following the same change again changes nothing.
func TestAJobPinnedToAProviderFollowsItsRenameAndRemoval(t *testing.T) {
	ctx := t.Context()
	cfg := config.New(t.TempDir()).In("default")
	pinnedJobs(t, cfg, "beta", map[string][2]string{"on-beta": {"beta", "vendor/model-a"}, "on-acme": {"acme", "a2"},
		"model-only": {"", "vendor/model-b"}})
	pins := JobPins{}
	for i := range 2 {
		said, err := pins.Follow(ctx, cfg, provider.Change{Provider: "beta", To: "gamma"})
		if err != nil {
			t.Fatal(err)
		}
		jobs, delayed := jobPins(t, cfg)
		if jobs["on-beta"] != [2]string{"gamma", "vendor/model-a"} || jobs["on-acme"] != [2]string{"acme", "a2"} ||
			jobs["model-only"] != [2]string{"", "vendor/model-b"} || !slices.Equal(delayed, []string{"gamma", "acme"}) {
			t.Fatalf("after beta became gamma the jobs pin %v and the delays are on %v", jobs, delayed)
		}
		var want []string
		if i == 0 {
			want = []string{"1 scheduled job"}
		}
		if !slices.Equal(said, want) {
			t.Fatalf("Follow said %v the %d time, want %v", said, i+1, want)
		}
	}
	for range 2 {
		if _, err := pins.Follow(ctx, cfg, provider.Change{Provider: "gamma"}); err != nil {
			t.Fatal(err)
		}
		jobs, delayed := jobPins(t, cfg)
		if jobs["on-beta"] != [2]string{} || jobs["on-acme"] != [2]string{"acme", "a2"} || jobs["model-only"] != [2]string{"", "vendor/model-b"} ||
			!slices.Equal(delayed, []string{"acme"}) {
			t.Fatalf("after gamma was removed the jobs pin %v and the delays are on %v", jobs, delayed)
		}
	}
	// An account change, a change no job names, and a change of no provider, also one to a name, which only a file edited by hand holds,
	// write nothing: the jobs pinned to a model alone, and the one unpinned since, keep what they have.
	for _, change := range []provider.Change{{Provider: "acme", Account: "main", To: "other"}, {Provider: "delta", To: "epsilon"}, {},
		{To: "zeta"}} {
		if said, err := pins.Follow(ctx, cfg, change); err != nil || len(said) != 0 {
			t.Fatalf("Follow(%+v) = %v, %v, want nothing changed", change, said, err)
		}
	}
	if jobs, delayed := jobPins(t, cfg); jobs["on-acme"] != [2]string{"acme", "a2"} || jobs["model-only"] != [2]string{"", "vendor/model-b"} ||
		!slices.Equal(delayed, []string{"acme"}) {
		t.Fatalf("a change that names no job's provider moved a pin or a delay: %v, %v", jobs, delayed)
	}
}

// pinSpecs declares the provider kind the registry test adds providers of.
type pinSpecs struct{}

func (pinSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// A provider renamed and then removed through the provider registry is followed by the jobs pinned to it, told as every follower of a
// provider change is, and by the jobs' default provider and model among the profile's settings.
func TestAProviderChangedThroughTheRegistryIsFollowedByJobs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	stores := sessions.New(root, nil)
	host := runner.New(root, nil, &stores.Registry, nil)
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		root.Close()
	})
	providers := provider.New(root)
	providers.Register(pinSpecs{})
	providers.Register(JobPins{})
	cronconfig.Register(root, host)
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	if err := root.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := root.In("default")
	for _, named := range []string{"beta", "acme"} {
		if _, err := providers.Add(cfg, "acme", named, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.SetAll(map[string]any{cronconfig.Provider: "beta", cronconfig.Model: "vendor/model-a"}); err != nil {
		t.Fatal(err)
	}
	pinnedJobs(t, cfg, "beta", map[string][2]string{"on-beta": {"beta", "vendor/model-a"}, "on-acme": {"acme", "a2"}})
	if err := providers.Rekey(ctx, cfg, "beta", "gamma"); err != nil {
		t.Fatal(err)
	}
	jobs, delayed := jobPins(t, cfg)
	if jobs["on-beta"] != [2]string{"gamma", "vendor/model-a"} || jobs["on-acme"] != [2]string{"acme", "a2"} ||
		!slices.Equal(delayed, []string{"gamma", "acme"}) {
		t.Fatalf("after beta became gamma the jobs pin %v and the delays are on %v", jobs, delayed)
	}
	if named, model := cfg.GetString(cronconfig.Provider), cfg.GetString(cronconfig.Model); named != "gamma" || model != "vendor/model-a" {
		t.Fatalf("after beta became gamma the jobs' defaults are %q/%q, want gamma and the model kept", named, model)
	}
	removed, err := providers.Remove(ctx, cfg, "gamma")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(removed.Named, "1 scheduled job") {
		t.Fatalf("the removal names %v as cleared, want the scheduled job among them", removed.Named)
	}
	jobs, delayed = jobPins(t, cfg)
	if jobs["on-beta"] != [2]string{} || jobs["on-acme"] != [2]string{"acme", "a2"} || !slices.Equal(delayed, []string{"acme"}) {
		t.Fatalf("after gamma was removed the jobs pin %v and the delays are on %v", jobs, delayed)
	}
	if named, model := cfg.GetString(cronconfig.Provider), cfg.GetString(cronconfig.Model); named != "" || model != "" {
		t.Fatalf("after gamma was removed the jobs' defaults are %q/%q, want both cleared", named, model)
	}
}

// A profile none of whose jobs or delays names the provider is written nothing: it gets no folder for jobs it never had.
func TestAProviderChangeWritesNothingForAProfileWithoutJobs(t *testing.T) {
	cfg := config.New(t.TempDir()).In("default")
	if said, err := (JobPins{}).Follow(t.Context(), cfg, provider.Change{Provider: "beta"}); err != nil || len(said) != 0 {
		t.Fatalf("Follow = %v, %v, want nothing", said, err)
	}
	if dir := storeOf(cfg).dir; fsx.Exists(dir) {
		t.Fatalf("a provider change made the jobs folder %s of a profile without jobs", dir)
	}
}
