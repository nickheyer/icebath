package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/app/tips"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

func newTestAppService(t *testing.T, withExtensions bool) (*service, *config.Config, *extensions.Extensions) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	appconfig.Register(cfg)

	var tm *terminal.Terminal
	var ext *extensions.Extensions
	if withExtensions {
		tm = terminal.New(cfg, hooks.New(cfg))
		ext = extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if ext != nil {
			ext.Close()
		}
		if tm != nil {
			tm.Close()
		}
		cfg.Close()
	})
	commands := slash.New()
	commands.Register(tipCommands{
		{Name: "background"},
		{Name: "style", LocalOnly: true, Setting: appconfig.Style},
		{Name: "mouse", LocalOnly: true, Setting: appconfig.Tracking},
		{Name: "theme", LocalOnly: true},
		{Name: "redraw", LocalOnly: true, UiAction: slash.ClientAction("redraw")},
	})
	return &service{config: cfg, verbs: &Verbs{extensions: ext}, slash: commands}, cfg, ext
}

func writeProfileStyle(t *testing.T, cfg *config.Config, filename, content string) {
	t.Helper()
	dir := stylesDir(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write via rename so WatchSkins sees the complete file in one filesystem event rather than empty-then-written.
	tmp := filepath.Join(t.TempDir(), filename)
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, filename)); err != nil {
		t.Fatal(err)
	}
}

func installStyleExtension(t *testing.T, cfg *config.Config, name string, enabled bool, files map[string]string) {
	t.Helper()
	dir := filepath.Join(extensions.Folder(cfg), name)
	stylesSubdir := filepath.Join(dir, "styles")
	if err := os.MkdirAll(stylesSubdir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: " + name + "\ntitle: " + name + "\n"
	if err := os.WriteFile(filepath.Join(dir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for filename, content := range files {
		if err := os.WriteFile(filepath.Join(stylesSubdir, filename), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if enabled {
		if err := cfg.Set(extensionsconfig.Of(name, extensionsconfig.Enabled), true); err != nil {
			t.Fatal(err)
		}
	}
}

func stylesByName(styles []*appv1.Style) map[string]*appv1.Style {
	out := make(map[string]*appv1.Style, len(styles))
	for _, st := range styles {
		out[st.GetName()] = st
	}
	return out
}

func TestStylesBuiltinsProfileExtensionAndLocalization(t *testing.T) {
	svc, cfg, _ := newTestAppService(t, true)

	installStyleExtension(t, cfg, "palette-ext", true, map[string]string{
		"aurora.yaml": `name: aurora
about: Northern lights
base: dracula
colors:
  accent: "#112233"
  ring:
    - "#112233"
    - "#445566"
`,
		"shadowed.yaml": `name: shadowed
about: From extension
base: light
colors:
  accent: "#abcdef"
`,
	})
	installStyleExtension(t, cfg, "disabled-ext", false, map[string]string{
		"hidden.yaml": `name: hidden
about: Should stay hidden
base: dracula
`,
	})

	writeProfileStyle(t, cfg, "custom-plain.yaml", `name: custom-plain
base: plain
`)
	writeProfileStyle(t, cfg, "tinted-plain.yaml", `name: tinted-plain
about: Plain with accent
base: plain
colors:
  accent: "#ff8800"
`)
	writeProfileStyle(t, cfg, "shadowed.yaml", `name: shadowed
about: From profile
base: taro
colors:
  accent: "#123456"
`)
	writeProfileStyle(t, cfg, "broken.yaml", ":::not valid yaml\n\t[")

	resp, err := svc.Styles(t.Context(), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Styles() error: %v", err)
	}
	if resp.GetActive() != stylefile.DefaultName {
		t.Errorf("Active = %q, want %q", resp.GetActive(), stylefile.DefaultName)
	}
	if resp.GetLight() != appconfig.LightDefault {
		t.Errorf("Light = %q, want %q", resp.GetLight(), appconfig.LightDefault)
	}
	if !slices.Equal(resp.GetParts(), stylefile.Parts()) {
		t.Errorf("Parts = %v, want %v", resp.GetParts(), stylefile.Parts())
	}

	builtins := stylefile.Builtins()
	wantOrder := make([]string, 0, len(builtins)+4)
	for _, spec := range builtins {
		wantOrder = append(wantOrder, spec.Name)
	}
	wantOrder = append(wantOrder, "custom-plain", "shadowed", "tinted-plain", "aurora")

	gotOrder := make([]string, len(resp.GetStyles()))
	for i, st := range resp.GetStyles() {
		gotOrder[i] = st.GetName()
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("style order = %v, want %v", gotOrder, wantOrder)
	}

	byName := stylesByName(resp.GetStyles())
	if _, ok := byName["hidden"]; ok {
		t.Errorf("disabled extension style hidden should not be listed")
	}

	for _, spec := range builtins {
		st := byName[spec.Name]
		if st == nil {
			t.Fatalf("missing built-in style %s", spec.Name)
		}
		if st.GetSource() != appv1.StyleSource_STYLE_SOURCE_BUILTIN {
			t.Errorf("%s Source = %v, want BUILTIN", spec.Name, st.GetSource())
		}
		if st.GetAbout() != spec.About || st.GetAbout() == "" {
			t.Errorf("%s About = %q, want %q", spec.Name, st.GetAbout(), spec.About)
		}
		if st.GetBase() != "" || st.GetFile() != "" || st.GetExtension() != "" {
			t.Errorf("%s unexpected metadata base=%q file=%q ext=%q", spec.Name, st.GetBase(), st.GetFile(), st.GetExtension())
		}
		if st.GetPlain() != spec.Plain {
			t.Errorf("%s Plain = %v, want %v", spec.Name, st.GetPlain(), spec.Plain)
		}
		if st.GetActive() != (spec.Name == stylefile.DefaultName) {
			t.Errorf("%s Active = %v, want %v", spec.Name, st.GetActive(), spec.Name == stylefile.DefaultName)
		}
		if spec.Plain {
			if len(st.GetColors()) != 0 || len(st.GetRing()) != 0 {
				t.Errorf("plain colors=%v ring=%v, want both empty", st.GetColors(), st.GetRing())
			}
			continue
		}
		if len(st.GetColors()) != len(stylefile.Parts()) {
			t.Errorf("%s color count = %d, want %d", spec.Name, len(st.GetColors()), len(stylefile.Parts()))
		}
		for part, rgb := range spec.Colors {
			if got := st.GetColors()[part]; got != rgb.Hex() {
				t.Errorf("%s colors[%s] = %q, want %q", spec.Name, part, got, rgb.Hex())
			}
		}
		wantRing := hexSlice(spec.Ring)
		if !slices.Equal(st.GetRing(), wantRing) {
			t.Errorf("%s ring = %v, want %v", spec.Name, st.GetRing(), wantRing)
		}
	}

	customPlain := byName["custom-plain"]
	if customPlain.GetSource() != appv1.StyleSource_STYLE_SOURCE_PROFILE ||
		customPlain.GetAbout() != "" ||
		customPlain.GetFile() != "styles/custom-plain.yaml" ||
		customPlain.GetBase() != "plain" ||
		!customPlain.GetPlain() ||
		len(customPlain.GetColors()) != 0 ||
		len(customPlain.GetRing()) != 0 {
		t.Errorf("custom-plain = %+v, want profile plain style with empty about/colors/ring", customPlain)
	}

	tintedPlain := byName["tinted-plain"]
	if tintedPlain.GetAbout() != "Plain with accent" ||
		tintedPlain.GetBase() != "plain" ||
		!tintedPlain.GetPlain() ||
		!maps.Equal(tintedPlain.GetColors(), map[string]string{"accent": "#ff8800"}) ||
		len(tintedPlain.GetRing()) != 0 {
		t.Errorf("tinted-plain = %+v, want plain style with only accent #ff8800", tintedPlain)
	}

	taroSpec, ok := stylefile.BuiltinSpec("taro")
	if !ok {
		t.Fatal("missing taro built-in spec")
	}
	shadowed := byName["shadowed"]
	if shadowed.GetSource() != appv1.StyleSource_STYLE_SOURCE_PROFILE ||
		shadowed.GetAbout() != "From profile" ||
		shadowed.GetFile() != "styles/shadowed.yaml" ||
		shadowed.GetExtension() != "" ||
		shadowed.GetBase() != "taro" ||
		shadowed.GetPlain() ||
		shadowed.GetColors()["accent"] != "#123456" ||
		shadowed.GetColors()["bg"] != taroSpec.Colors["bg"].Hex() ||
		!slices.Equal(shadowed.GetRing(), hexSlice(taroSpec.Ring)) {
		t.Errorf("shadowed = %+v, want profile style overriding extension style", shadowed)
	}

	draculaSpec, ok := stylefile.BuiltinSpec("dracula")
	if !ok {
		t.Fatal("missing dracula built-in spec")
	}
	aurora := byName["aurora"]
	if aurora.GetSource() != appv1.StyleSource_STYLE_SOURCE_EXTENSION ||
		aurora.GetExtension() != "palette-ext" ||
		aurora.GetFile() != "" ||
		aurora.GetAbout() != "Northern lights" ||
		aurora.GetBase() != "dracula" ||
		aurora.GetPlain() ||
		aurora.GetColors()["accent"] != "#112233" ||
		aurora.GetColors()["bg"] != draculaSpec.Colors["bg"].Hex() ||
		!slices.Equal(aurora.GetRing(), []string{"#112233", "#445566"}) {
		t.Errorf("aurora = %+v, want extension style inheriting dracula with overrides", aurora)
	}

	spoken := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"style:blackwall:about": {Text: "Fast schwarz mit rotem Akzent"},
		"style:plain:about":     {Text: "16 Farben und ASCII-Rahmen"},
		"From profile":          {Text: "Should not translate profile about"},
		"Northern lights":       {Text: "Should not translate extension about"},
	})
	locResp, err := svc.Styles(lang.With(t.Context(), spoken), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("localized Styles() error: %v", err)
	}
	locByName := stylesByName(locResp.GetStyles())
	if got := locByName["blackwall"].GetAbout(); got != "Fast schwarz mit rotem Akzent" {
		t.Errorf("localized blackwall About = %q, want translated string", got)
	}
	if got := locByName["plain"].GetAbout(); got != "16 Farben und ASCII-Rahmen" {
		t.Errorf("localized plain About = %q, want translated string", got)
	}
	if got := locByName["shadowed"].GetAbout(); got != "From profile" {
		t.Errorf("profile style About = %q, want verbatim %q", got, "From profile")
	}
	if got := locByName["aurora"].GetAbout(); got != "Northern lights" {
		t.Errorf("extension style About = %q, want verbatim %q", got, "Northern lights")
	}
	if got := locByName["custom-plain"].GetAbout(); got != "" {
		t.Errorf("omitted profile style About = %q, want empty", got)
	}
}

func TestWear(t *testing.T) {
	svc, cfg, _ := newTestAppService(t, false)
	writeProfileStyle(t, cfg, "ocean.yaml", "name: ocean\nbase: dracula\n")

	got, err := svc.Wear(t.Context(), &appv1.WearRequest{Profile: "default", Name: " DRACULA "})
	if err != nil {
		t.Fatalf("activating DRACULA style failed: %v", err)
	}
	if got.GetName() != "dracula" {
		t.Errorf("active DRACULA style Name = %q, want dracula", got.GetName())
	}

	listed, err := svc.Styles(t.Context(), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Styles() error: %v", err)
	}
	if listed.GetActive() != "dracula" {
		t.Errorf("Active = %q, want dracula", listed.GetActive())
	}
	for _, st := range listed.GetStyles() {
		if st.GetActive() != (st.GetName() == "dracula") {
			t.Errorf("%s Active = %v, want %v", st.GetName(), st.GetActive(), st.GetName() == "dracula")
		}
	}

	got, err = svc.Wear(t.Context(), &appv1.WearRequest{Profile: "default", Name: "ocean"})
	if err != nil {
		t.Fatalf("activating ocean style failed: %v", err)
	}
	if got.GetName() != "ocean" {
		t.Errorf("active ocean style Name = %q, want ocean", got.GetName())
	}

	_, err = svc.Wear(t.Context(), &appv1.WearRequest{Profile: "default", Name: "missing"})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("activating missing style code = %v, want CodeNotFound (err=%v)", connect.CodeOf(err), err)
	}
}

func TestPaintInPlaceAndFork(t *testing.T) {
	svc, cfg, _ := newTestAppService(t, true)
	installStyleExtension(t, cfg, "palette-ext", true, map[string]string{
		"aurora.yaml": `name: aurora
about: Northern lights
base: dracula
colors:
  ice: "#112244"
  ring:
    - "#112233"
    - "#445566"
`,
	})

	// Reject invalid part, invalid color, and unknown style.
	if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Part: "border", Color: "#ff8800"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Paint invalid part code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Part: "", Color: "#ff8800"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Paint empty part code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	for _, badColor := range []string{"", "ff8800", "#12345", "#gggggg"} {
		if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Part: "accent", Color: badColor}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Paint(%q) code = %v, want CodeInvalidArgument", badColor, connect.CodeOf(err))
		}
	}
	if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "missing", Part: "accent", Color: "#ff8800"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Paint missing style code = %v, want CodeNotFound", connect.CodeOf(err))
	}

	// The first edit forks the active built-in style.
	res, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "blackwall", Part: "accent", Color: "#ff8800"})
	if err != nil {
		t.Fatalf("Paint(blackwall, accent) error: %v", err)
	}
	if res.GetStyle() != "blackwall-custom" || res.GetFile() != "styles/blackwall-custom.yaml" || !res.GetForked() {
		t.Fatalf("Paint(blackwall) = %+v, want forked blackwall-custom", res)
	}

	// Second edit against built-in blackwall reuses blackwall-custom without losing earlier edits.
	res, err = svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "blackwall", Part: "ice", Color: "#00aaff"})
	if err != nil {
		t.Fatalf("second Paint(blackwall, ice) error: %v", err)
	}
	if res.GetStyle() != "blackwall-custom" || !res.GetForked() {
		t.Fatalf("second Paint(blackwall) = %+v, want forked reuse of blackwall-custom", res)
	}

	// Editing the profile style directly edits in place without forking.
	res, err = svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Part: "text", Color: "#eeeeee"})
	if err != nil {
		t.Fatalf("in-place Paint(active, text) error: %v", err)
	}
	if res.GetStyle() != "blackwall-custom" || res.GetForked() {
		t.Fatalf("in-place Paint(active) = %+v, want Forked=false on blackwall-custom", res)
	}

	listed, err := svc.Styles(t.Context(), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Styles() error: %v", err)
	}
	if listed.GetActive() != "blackwall-custom" {
		t.Errorf("Active = %q, want blackwall-custom", listed.GetActive())
	}
	blackwallSpec, _ := stylefile.BuiltinSpec("blackwall")
	custom := stylesByName(listed.GetStyles())["blackwall-custom"]
	if custom == nil {
		t.Fatal("missing blackwall-custom in Styles()")
	}
	if custom.GetBase() != "blackwall" ||
		custom.GetPlain() ||
		custom.GetColors()["accent"] != "#ff8800" ||
		custom.GetColors()["ice"] != "#00aaff" ||
		custom.GetColors()["text"] != "#eeeeee" ||
		custom.GetColors()["bg"] != blackwallSpec.Colors["bg"].Hex() {
		t.Errorf("blackwall-custom = %+v, want all three overrides plus blackwall base colors", custom)
	}

	// Forking plain preserves Plain=true and stores only the overridden color.
	res, err = svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "plain", Part: "accent", Color: "#11aa22"})
	if err != nil {
		t.Fatalf("Paint(plain) error: %v", err)
	}
	if res.GetStyle() != "plain-custom" || !res.GetForked() {
		t.Fatalf("Paint(plain) = %+v, want forked plain-custom", res)
	}
	listed, err = svc.Styles(t.Context(), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Styles() error: %v", err)
	}
	plainCustom := stylesByName(listed.GetStyles())["plain-custom"]
	if plainCustom == nil || plainCustom.GetBase() != "plain" || !plainCustom.GetPlain() ||
		!maps.Equal(plainCustom.GetColors(), map[string]string{"accent": "#11aa22"}) || len(plainCustom.GetRing()) != 0 {
		t.Errorf("plain-custom = %+v, want Plain=true with only accent #11aa22", plainCustom)
	}

	// Forking an extension style copies its base, ring, and prior color overrides.
	res, err = svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "aurora", Part: "accent", Color: "#cc3399"})
	if err != nil {
		t.Fatalf("Paint(aurora) error: %v", err)
	}
	if res.GetStyle() != "aurora-custom" || res.GetFile() != "styles/aurora-custom.yaml" || !res.GetForked() {
		t.Fatalf("Paint(aurora) = %+v, want forked aurora-custom", res)
	}
	listed, err = svc.Styles(t.Context(), &appv1.StylesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Styles() error: %v", err)
	}
	auroraCustom := stylesByName(listed.GetStyles())["aurora-custom"]
	if auroraCustom == nil ||
		auroraCustom.GetSource() != appv1.StyleSource_STYLE_SOURCE_PROFILE ||
		auroraCustom.GetBase() != "dracula" ||
		auroraCustom.GetColors()["accent"] != "#cc3399" ||
		auroraCustom.GetColors()["ice"] != "#112244" ||
		!slices.Equal(auroraCustom.GetRing(), []string{"#112233", "#445566"}) {
		t.Errorf("aurora-custom = %+v, want copied dracula base, ice #112244, ring, and accent #cc3399", auroraCustom)
	}

	// Forking the light style updates theme.light without overwriting theme.style.
	if err := cfg.Set(appconfig.Style, "dracula"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(appconfig.Light, "light"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "light", Part: "accent", Color: "#224488"}); err != nil {
		t.Fatalf("Paint(light) error: %v", err)
	}
	if got := cfg.GetString(appconfig.Light); got != "light-custom" {
		t.Errorf("theme.light = %q, want light-custom", got)
	}
	if got := cfg.GetString(appconfig.Style); got != "dracula" {
		t.Errorf("theme.style = %q, want dracula unchanged", got)
	}

	// Conflicting pre-existing file at taro-custom.yaml with a different style name fails precondition.
	writeProfileStyle(t, cfg, "taro-custom.yaml", "name: other\nbase: taro\n")
	if _, err := svc.Paint(t.Context(), &appv1.PaintRequest{Profile: "default", Style: "taro", Part: "accent", Color: "#ff8800"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Paint with conflicting fork file code = %v, want CodeFailedPrecondition", connect.CodeOf(err))
	}
}

func TestSkinsEtagAndGreet(t *testing.T) {
	svc, cfg, _ := newTestAppService(t, false)
	if got := svc.Greeting(); got != "skins" {
		t.Errorf("Greeting() = %q, want skins", got)
	}

	empty, err := svc.Skins(t.Context(), &appv1.SkinsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("empty Skins() error: %v", err)
	}
	if len(empty.GetSkins()) != 0 || empty.GetEtag() != "" {
		t.Errorf("empty Skins() = (%d skins, etag=%q), want (0, empty)", len(empty.GetSkins()), empty.GetEtag())
	}
	helloMsg, err := svc.Greet(t.Context(), server.Hello{Profile: "default"})
	if err != nil {
		t.Fatalf("empty Greet() error: %v", err)
	}
	helloResp, ok := helloMsg.(*appv1.SkinsResponse)
	if !ok || len(helloResp.GetSkins()) != 0 || helloResp.GetEtag() != "" {
		t.Errorf("empty Greet() = %T %+v, want empty SkinsResponse", helloMsg, helloMsg)
	}

	writeProfileStyle(t, cfg, "beta.yaml", "name: beta\nbase: dracula\n")
	writeProfileStyle(t, cfg, "alpha.yaml", "name: alpha\nbase: light\n")
	writeProfileStyle(t, cfg, "notes.txt", "ignored")

	resp, err := svc.Skins(t.Context(), &appv1.SkinsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Skins() error: %v", err)
	}
	if len(resp.GetSkins()) != 2 || resp.GetSkins()[0].GetName() != "alpha" || resp.GetSkins()[1].GetName() != "beta" {
		t.Fatalf("Skins() names = %+v, want [alpha beta]", resp.GetSkins())
	}
	if len(resp.GetEtag()) != etagDigits {
		t.Errorf("len(Etag) = %d (%q), want %d", len(resp.GetEtag()), resp.GetEtag(), etagDigits)
	}

	helloMsg, err = svc.Greet(t.Context(), server.Hello{Profile: "default"})
	if err != nil {
		t.Fatalf("Greet() error: %v", err)
	}
	helloResp = helloMsg.(*appv1.SkinsResponse)
	if len(helloResp.GetSkins()) != 0 || helloResp.GetEtag() != resp.GetEtag() {
		t.Errorf("Greet() = (%d skins, etag=%q), want (0, %q)", len(helloResp.GetSkins()), helloResp.GetEtag(), resp.GetEtag())
	}

	writeProfileStyle(t, cfg, "alpha.yaml", "name: alpha\nbase: taro\n")
	changed, err := svc.Skins(t.Context(), &appv1.SkinsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("updated Skins() error: %v", err)
	}
	if changed.GetEtag() == resp.GetEtag() || changed.GetEtag() == "" {
		t.Errorf("updated Etag = %q, want a new non-empty tag distinct from %q", changed.GetEtag(), resp.GetEtag())
	}
}

func TestWatchSkinsInitialAndUpdates(t *testing.T) {
	t.Run("initial send and live updates", func(t *testing.T) {
		svc, cfg, _ := newTestAppService(t, false)
		services := connect.NewServer()
		svc.Mount(services)
		client := appv1connect.NewAppServiceClient(connect.NewClient(connectinprocess.New(services)))

		watchCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		stream, err := client.WatchSkins(watchCtx, &appv1.WatchSkinsRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("WatchSkins() error: %v", err)
		}

		type update struct {
			resp *appv1.SkinsResponse
			err  error
		}
		ch := make(chan update, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				resp, recvErr := stream.Receive()
				item := update{resp: resp, err: recvErr}
				select {
				case ch <- item:
				case <-watchCtx.Done():
					return
				}
				if recvErr != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			cancel()
			_ = stream.Close()
			<-done
		})

		recv := func(step string) *appv1.SkinsResponse {
			t.Helper()
			select {
			case got := <-ch:
				if got.err != nil {
					t.Fatalf("%s: stream error: %v", step, got.err)
				}
				return got.resp
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: timed out waiting for WatchSkins update", step)
				return nil
			}
		}

		first := recv("initial")
		if len(first.GetSkins()) != 0 || first.GetEtag() != "" {
			t.Fatalf("initial update = (%d skins, etag=%q), want empty", len(first.GetSkins()), first.GetEtag())
		}

		writeProfileStyle(t, cfg, "sunset.yaml", "name: sunset\nbase: blackwall\n")
		added := recv("after add")
		if len(added.GetSkins()) != 1 || added.GetSkins()[0].GetName() != "sunset" || added.GetEtag() == "" {
			t.Fatalf("added update = (%d skins, etag=%q), want sunset with non-empty etag", len(added.GetSkins()), added.GetEtag())
		}

		if err := os.Remove(filepath.Join(stylesDir(cfg), "sunset.yaml")); err != nil {
			t.Fatal(err)
		}
		removed := recv("after remove")
		if len(removed.GetSkins()) != 0 || removed.GetEtag() != "" {
			t.Fatalf("removed update = (%d skins, etag=%q), want empty", len(removed.GetSkins()), removed.GetEtag())
		}
	})

	t.Run("skips initial send when etag matches", func(t *testing.T) {
		svc, cfg, _ := newTestAppService(t, false)
		writeProfileStyle(t, cfg, "ocean.yaml", "name: ocean\nbase: dracula\n")

		initial, err := svc.Skins(t.Context(), &appv1.SkinsRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("Skins() error: %v", err)
		}
		if initial.GetEtag() == "" {
			t.Fatal("expected non-empty initial etag")
		}

		services := connect.NewServer()
		svc.Mount(services)
		client := appv1connect.NewAppServiceClient(connect.NewClient(connectinprocess.New(services)))

		watchCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		stream, err := client.WatchSkins(watchCtx, &appv1.WatchSkinsRequest{Profile: "default", Etag: initial.GetEtag()})
		if err != nil {
			t.Fatalf("WatchSkins() error: %v", err)
		}

		type update struct {
			resp *appv1.SkinsResponse
			err  error
		}
		ch := make(chan update, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				resp, recvErr := stream.Receive()
				item := update{resp: resp, err: recvErr}
				select {
				case ch <- item:
				case <-watchCtx.Done():
					return
				}
				if recvErr != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			cancel()
			_ = stream.Close()
			<-done
		})

		select {
		case got := <-ch:
			t.Fatalf("expected initial matching etag to be skipped, got (%+v, err=%v)", got.resp, got.err)
		case <-time.After(60 * time.Millisecond):
		}

		writeProfileStyle(t, cfg, "amber.yaml", "name: amber\nbase: taro\n")
		select {
		case got := <-ch:
			if got.err != nil {
				t.Fatalf("stream error after change: %v", got.err)
			}
			if got.resp.GetEtag() == initial.GetEtag() || len(got.resp.GetSkins()) != 2 {
				t.Fatalf("post-change update = (%d skins, etag=%q), want 2 skins and new etag", len(got.resp.GetSkins()), got.resp.GetEtag())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for WatchSkins update after adding amber.yaml")
		}
	})
}

// tipCommands are the slash commands the tips tests match tips against.
type tipCommands []slash.Command

func (c tipCommands) Commands(*config.Config) []slash.Command { return c }

func tipTextsOf(list []tips.Tip) []string {
	out := make([]string, len(list))
	for i, tip := range list {
		out[i] = tip.Text
	}
	return out
}

// TestTipsFollowTheCommandsTheCallerIsOffered verifies that Tips gives every tip to a caller that names no surface, and gives a
// named surface the tips about commands it is offered: the style tip to every client, the mouse tip only to a terminal, which the
// mouse setting is for, and no tip about a client action to a client that did not declare it.
func TestTipsFollowTheCommandsTheCallerIsOffered(t *testing.T) {
	svc, _, _ := newTestAppService(t, false)
	wantPlaceholders := tipTextsOf(tips.Placeholders())

	cases := []struct {
		name    string
		surface string
		want    []string
	}{
		{"no surface returns every tip", "", tipTextsOf(tips.All())},
		{"terminal", "tui", []string{"/background ", "/style ", "/theme ", "/mouse "}},
		{"web client wears styles and has no terminal mouse", "web", []string{"/background ", "/style ", "/theme "}},
		{"command line", "cli", []string{"/background ", "/style ", "/theme "}},
		{"chat app", "telegram", []string{"/background "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := svc.Tips(t.Context(), &appv1.TipsRequest{Surface: tc.surface})
			if err != nil {
				t.Fatalf("Tips(%q) error: %v", tc.surface, err)
			}
			got := resp.GetTips()
			if len(got) != len(tc.want) {
				t.Fatalf("Tips(%q) = %v, want %d tips starting with %v", tc.surface, got, len(tc.want), tc.want)
			}
			for i, prefix := range tc.want {
				if !strings.HasPrefix(got[i], prefix) {
					t.Errorf("Tips(%q)[%d] = %q, want a tip starting with %q", tc.surface, i, got[i], prefix)
				}
			}
			if !slices.Equal(resp.GetPlaceholders(), wantPlaceholders) {
				t.Errorf("Placeholders() = %d entries, want %d", len(resp.GetPlaceholders()), len(wantPlaceholders))
			}
		})
	}

	spoken := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"tips.t001":            {Text: "Hintergrundtipp"},
		"tips.t030":            {Text: "Stiltipp"},
		"tips.placeholder.p01": {Text: "Beispielanfrage"},
	})
	resp, err := svc.Tips(lang.With(t.Context(), spoken), &appv1.TipsRequest{Surface: "tui"})
	if err != nil {
		t.Fatalf("localized Tips() error: %v", err)
	}
	if len(resp.GetTips()) == 0 {
		t.Fatal("localized Tips() returned empty tips")
	}
	if resp.GetTips()[0] != "Hintergrundtipp" {
		t.Errorf("localized Tips()[0] = %q, want Hintergrundtipp", resp.GetTips()[0])
	}
	if !slices.Contains(resp.GetTips(), "Stiltipp") {
		t.Errorf("localized Tips() missing translated tips.t030")
	}
	if len(resp.GetPlaceholders()) == 0 {
		t.Fatal("localized Tips() returned empty placeholders")
	}
	if resp.GetPlaceholders()[0] != "Beispielanfrage" {
		t.Errorf("localized Placeholders()[0] = %q, want Beispielanfrage", resp.GetPlaceholders()[0])
	}
}
