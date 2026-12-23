package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// owner is a server registrant whose feature owns picker kinds.
type owner []config.Picker

func (owner) Mount(*connect.Server) {}

func (o owner) Pickers() []config.Picker { return o }

// owning returns a server registry in which one feature owns the given pickers.
func owning(pickers ...config.Picker) *server.Registry {
	registry := &server.Registry{}
	registry.Register(owner(pickers))
	return registry
}

// nothing is a picker that lists no choices.
func nothing(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
	return config.PickerResult{}, nil
}

func optionsFixture(t *testing.T, host *server.Registry, sections ...config.Section) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if len(sections) > 0 {
		cfg.Register(config.Sections(sections))
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, providers: &provider.Registry{}, host: host}, cfg
}

func optionByValue(options []*configv1.Option, value string) *configv1.Option {
	for _, opt := range options {
		if opt.GetValue() == value {
			return opt
		}
	}
	return nil
}

func values(options []*configv1.Option) []string {
	out := make([]string, len(options))
	for i, option := range options {
		out[i] = option.GetValue()
	}
	return out
}

func TestOptionsRefusesWhatItCannotAnswer(t *testing.T) {
	failing := errors.New("the catalog is closed")
	s, _ := optionsFixture(t, owning(
		config.Picker{Kind: "failing", Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{}, failing
		}},
		config.Picker{Kind: "denied", Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{}, connect.NewError(connect.CodePermissionDenied, "Only a client on this computer may list these.")
		}},
		config.Picker{Kind: "ended", Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{}, context.Canceled
		}},
	))
	ctx := context.Background()
	if _, err := s.Options(ctx, &configv1.OptionsRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty request error = %v, want CodeInvalidArgument", err)
	}
	if _, err := s.Options(ctx, &configv1.OptionsRequest{Key: "does.not.exist"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown key error = %v, want CodeNotFound", err)
	}
	if _, err := s.Options(ctx, &configv1.OptionsRequest{Picks: "failing"}); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("failing picker error = %v, want CodeInternal", err)
	}
	if _, err := s.Options(ctx, &configv1.OptionsRequest{Picks: "denied"}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("picker's own Connect error = %v, want CodePermissionDenied", err)
	}
	if _, err := s.Options(ctx, &configv1.OptionsRequest{Picks: "ended"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ended request error = %v, want context.Canceled", err)
	}
	// A kind nobody owns lists nothing and takes a typed value.
	unowned, err := s.Options(ctx, &configv1.OptionsRequest{Picks: "unowned:x"})
	if err != nil {
		t.Fatalf("Options(unowned): %v", err)
	}
	if len(unowned.GetOptions()) != 0 || !unowned.GetAllowCustom() || unowned.GetPicks() != "unowned:x" ||
		unowned.GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_SERVER {
		t.Fatalf("unowned response = %+v", unowned)
	}
}

func TestOptionsListsWhatSettingsDeclare(t *testing.T) {
	s, cfg := optionsFixture(t, nil, config.Section{
		Key:   "api",
		Title: "API",
		Settings: []config.Setting{
			{Key: "api.mode", Title: "Mode", Default: "fast", Options: config.Options(
				config.Option{Value: "fast", Title: "Fast", About: "Lower latency"},
				config.Option{Value: "safe", About: "Extra checks"},
			)},
			{Key: "api.on", Title: "On", Default: true},
			{
				Key:     "api.routes",
				Title:   "Routes",
				Default: map[string]any{},
				Entry: &config.Entry{
					Noun: "route",
					Fields: []config.Setting{
						{Key: "policy", Title: "Policy", Default: "allow", Options: config.Options(
							config.Option{Value: "allow", Title: "Allow", About: "Permit traffic"},
							config.Option{Value: "deny", Title: "Deny", About: "Block traffic"},
						)},
						{Key: "tag", Title: "Tag", Default: "", NamesOf: func(values *config.Config) []config.Option {
							return []config.Option{{Value: values.Profile(), Title: "Profile " + values.Profile()}}
						}},
					},
				},
			},
		},
	})
	if err := cfg.Set("api.routes", map[string]any{"edge": map[string]any{"policy": "deny"}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Declared options are the only values, the one in force is marked, and an untitled option is titled by its value.
	mode, err := s.Options(ctx, &configv1.OptionsRequest{Key: "api.mode"})
	if err != nil {
		t.Fatalf("Options(api.mode): %v", err)
	}
	if mode.GetAllowCustom() || mode.GetMulti() || mode.GetPicks() != "" || !slices.Equal(values(mode.GetOptions()), []string{"fast", "safe"}) {
		t.Fatalf("api.mode response = %+v", mode)
	}
	if fast, safe := optionByValue(mode.GetOptions(), "fast"), optionByValue(mode.GetOptions(), "safe"); !fast.GetCurrent() ||
		safe.GetCurrent() || safe.GetTitle() != "safe" || fast.GetDescription() != "Lower latency" {
		t.Fatalf("api.mode options = %+v", mode.GetOptions())
	}
	// Every word of the query has to be found, in any of the texts of an option.
	if found, _ := s.Options(ctx, &configv1.OptionsRequest{Key: "api.mode", Query: " LOWER fast "}); !slices.Equal(values(found.GetOptions()), []string{"fast"}) {
		t.Fatalf("query matched %v, want fast alone", values(found.GetOptions()))
	}
	if found, _ := s.Options(ctx, &configv1.OptionsRequest{Key: "api.mode", Query: "fast checks"}); len(found.GetOptions()) != 0 {
		t.Fatalf("query matched %v, want nothing", values(found.GetOptions()))
	}
	// A switch has no list and takes no typed value.
	if on, _ := s.Options(ctx, &configv1.OptionsRequest{Key: "api.on"}); on.GetAllowCustom() || len(on.GetOptions()) != 0 {
		t.Fatalf("api.on response = %+v", on)
	}
	// The field of one table entry marks the value that entry holds.
	entry, err := s.Options(ctx, &configv1.OptionsRequest{Key: "api.routes.edge.policy"})
	if err != nil {
		t.Fatalf("Options(api.routes.edge.policy): %v", err)
	}
	if deny := optionByValue(entry.GetOptions(), "deny"); !deny.GetCurrent() || optionByValue(entry.GetOptions(), "allow").GetCurrent() {
		t.Fatalf("entry policy options = %+v", entry.GetOptions())
	}
	// Names are suggestions, so a typed value is taken beside them.
	names, err := s.Options(ctx, &configv1.OptionsRequest{Key: "api.routes.*.tag"})
	if err != nil {
		t.Fatalf("Options(api.routes.*.tag): %v", err)
	}
	if !names.GetAllowCustom() || optionByValue(names.GetOptions(), "default").GetTitle() != "Profile default" {
		t.Fatalf("entry names response = %+v", names)
	}
}

func TestOptionsAsksTheOwnerOfThePickerKind(t *testing.T) {
	var asked []config.PickerQuery
	models := func(_ context.Context, _ *config.Config, query config.PickerQuery) (config.PickerResult, error) {
		asked = append(asked, query)
		return config.PickerResult{Note: "One provider is still loading.", Options: []config.PickerOption{
			{Value: "auto", Title: "Automatic", Badge: "Ready"},
			{Value: "vendor-a/model-a", Title: "Model A", Group: "Vendor A", Badge: "Default"},
			{Value: "vendor-a/model-b", Group: "Vendor A", Unavailable: true},
			{Value: "vendor-a/model-a", Title: "Listed twice"},
		}}, nil
	}
	s, _ := optionsFixture(t, owning(
		config.Picker{Kind: "model", Custom: true, Search: true, Choices: models},
		config.Picker{Kind: "device", Local: true, Choices: nothing},
		config.Picker{Kind: "model", Choices: nothing},
		config.Picker{Kind: "level", Sole: true, Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{Options: []config.PickerOption{{Value: "low"}, {Value: "high"}}}, nil
		}},
	), config.Section{
		Key:   "demo",
		Title: "Demo",
		Settings: []config.Setting{
			{Key: "demo.model", Title: "Model", Default: "auto", Picks: "model:vendor-a", Options: config.Options(
				config.Option{Value: "auto", Title: "Auto", About: "Chosen for you"},
				config.Option{Value: "none", Title: "None"},
			)},
			{Key: "demo.models", Title: "Models", Default: []string{}, Picks: "model"},
			{Key: "demo.text", Title: "Text", Default: ""},
			{Key: "demo.level", Title: "Level", Default: "low", Picks: "level", Options: config.Options(
				config.Option{Value: "low"}, config.Option{Value: "medium"}, config.Option{Value: "high"},
			)},
		},
	})
	ctx := context.Background()

	// An owner that is the sole source of its kind leaves out the options the setting declares.
	if level, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.level"}); err != nil || level.GetAllowCustom() ||
		!slices.Equal(values(level.GetOptions()), []string{"low", "high"}) || !level.GetOptions()[0].GetCurrent() {
		t.Fatalf("demo.level response = %+v, err %v", level, err)
	}
	asked = nil
	// The owner is asked with the setting and the parameter, its choice replaces the declared option of the same value in place, and
	// the first registered owner of a kind is the one asked.
	one, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.model"})
	if err != nil {
		t.Fatalf("Options(demo.model): %v", err)
	}
	if len(asked) != 1 || asked[0].Key != "demo.model" || asked[0].Param != "vendor-a" || asked[0].Setting.Key != "demo.model" {
		t.Fatalf("owner was asked %+v", asked)
	}
	if !slices.Equal(values(one.GetOptions()), []string{"auto", "none", "vendor-a/model-a", "vendor-a/model-b"}) {
		t.Fatalf("demo.model values = %v", values(one.GetOptions()))
	}
	if auto := one.GetOptions()[0]; auto.GetTitle() != "Automatic" || auto.GetBadge() != "Ready" || !auto.GetCurrent() {
		t.Fatalf("auto option = %+v", auto)
	}
	if a, b := one.GetOptions()[2], one.GetOptions()[3]; a.GetTitle() != "Model A" || a.GetGroup() != "Vendor A" || a.GetBadge() != "Default" ||
		b.GetTitle() != "vendor-a/model-b" || !b.GetUnavailable() {
		t.Fatalf("picked options = %+v, %+v", a, b)
	}
	if !one.GetAllowCustom() || one.GetMulti() || one.GetPicks() != "model:vendor-a" || one.GetNote() != "One provider is still loading." ||
		one.GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_SERVER {
		t.Fatalf("demo.model response = %+v", one)
	}
	// A list setting picks several.
	if many, _ := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.models"}); !many.GetMulti() || len(many.GetOptions()) != 3 {
		t.Fatalf("demo.models response = %+v", many)
	}
	// A kind asked for by name alone reaches its owner with no setting, and a kind named beside a key presents that setting with it.
	asked = nil
	if _, err := s.Options(ctx, &configv1.OptionsRequest{Picks: "model: vendor-b "}); err != nil || len(asked) != 1 || asked[0].Key != "" ||
		asked[0].Param != "vendor-b" {
		t.Fatalf("Options(model:vendor-b) asked %+v, err %v", asked, err)
	}
	other, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.text", Picks: "device"})
	if err != nil {
		t.Fatalf("Options(demo.text as device): %v", err)
	}
	if other.GetPicks() != "device" || other.GetAllowCustom() || other.GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_CLIENT_PREFERRED {
		t.Fatalf("demo.text as device = %+v", other)
	}
}

func TestOptionsKeepsWrittenValuesAndHidesSecrets(t *testing.T) {
	var asked config.PickerQuery
	s, cfg := optionsFixture(t, owning(config.Picker{Kind: "model", Custom: true, Search: true,
		Choices: func(_ context.Context, _ *config.Config, query config.PickerQuery) (config.PickerResult, error) {
			asked = query
			return config.PickerResult{Options: []config.PickerOption{
				{Value: "vendor-a/model-a", Title: "Model A", Group: "Vendor A"},
				{Value: "", Title: "Provider default"},
			}}, nil
		}}), config.Section{
		Key:   "demo",
		Title: "Demo",
		Settings: []config.Setting{
			{Key: "demo.model", Title: "Model", Default: "vendor-a/model-a", Picks: "model"},
			{Key: "demo.kind", Title: "Kind", Default: "one", Options: config.Options(
				config.Option{Value: "one", Title: "One"},
				config.Option{Value: "two", Title: "Two"},
			)},
			{Key: "demo.models", Title: "Models", Default: []string{}, Picks: "model"},
			{Key: "demo.secret", Title: "Secret", Default: "", Secret: true, Picks: "model"},
		},
	})
	t.Setenv("MY_MODEL", "vendor-a/model-a")
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	written := strings.Join([]string{
		"demo:",
		"  model: ${MY_MODEL}",
		"  kind: three",
		"  models:",
		"    - vendor-a/model-a",
		"    - ${FALLBACK_MODEL}",
		"    - vendor-z/custom-model",
		"  secret: top-secret-token",
		"",
	}, "\n")
	if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// A variable reference is listed first as written, and the value it expands to is not the one marked.
	model, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.model"})
	if err != nil {
		t.Fatalf("Options(demo.model): %v", err)
	}
	if first := model.GetOptions()[0]; first.GetValue() != "${MY_MODEL}" || !first.GetCurrent() || first.GetBadge() != "Env" ||
		first.GetGroup() != "Current" {
		t.Fatalf("variable reference option = %+v", first)
	}
	if expanded := optionByValue(model.GetOptions(), "vendor-a/model-a"); expanded.GetCurrent() {
		t.Fatalf("expanded value is marked current beside ${MY_MODEL}: %+v", expanded)
	}
	// A written empty text marks the choice whose value is empty and no other.
	if now := texts(" "); !now.blank || len(now.values) != 0 {
		t.Fatalf("texts of a blank text = %+v", now)
	}
	blank := marked([]*configv1.Option{{Value: ""}, {Value: "vendor-a/model-a"}}, held{blank: true})
	if len(blank) != 2 || !blank[0].GetCurrent() || blank[1].GetCurrent() {
		t.Fatalf("blank options = %+v", blank)
	}
	// A written value the options refuse is still listed, since it is the one on disk.
	kind, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.kind"})
	if err != nil {
		t.Fatalf("Options(demo.kind): %v", err)
	}
	if three := optionByValue(kind.GetOptions(), "three"); !three.GetCurrent() || three.GetBadge() != "Current" {
		t.Fatalf("refused value option = %+v", three)
	}
	// A list marks the choices it holds and keeps the references and typed values it holds besides.
	list, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.models"})
	if err != nil {
		t.Fatalf("Options(demo.models): %v", err)
	}
	if !slices.Equal(values(list.GetOptions()), []string{"${FALLBACK_MODEL}", "vendor-z/custom-model", "vendor-a/model-a", ""}) {
		t.Fatalf("demo.models values = %v", values(list.GetOptions()))
	}
	for value, badge := range map[string]string{"vendor-a/model-a": "", "${FALLBACK_MODEL}": "Env", "vendor-z/custom-model": "Current"} {
		if option := optionByValue(list.GetOptions(), value); !option.GetCurrent() || option.GetBadge() != badge {
			t.Fatalf("list option %q = %+v, want current with badge %q", value, option, badge)
		}
	}
	// The search keeps a held value only when it matches.
	if found, _ := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.models", Query: "custom"}); !slices.Equal(values(found.GetOptions()),
		[]string{"vendor-z/custom-model"}) {
		t.Fatalf("query matched %v, want the typed value alone", values(found.GetOptions()))
	}
	// A secret is never listed, marked, or handed to the picker.
	secret, err := s.Options(ctx, &configv1.OptionsRequest{Key: "demo.secret"})
	if err != nil {
		t.Fatalf("Options(demo.secret): %v", err)
	}
	if optionByValue(secret.GetOptions(), "top-secret-token") != nil || slices.ContainsFunc(secret.GetOptions(), (*configv1.Option).GetCurrent) ||
		asked.Key != "demo.secret" {
		t.Fatalf("secret response = %+v after asking %+v", secret.GetOptions(), asked)
	}
}
