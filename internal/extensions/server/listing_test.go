package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/manifests"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
)

// seedCatalog writes entries as the fresh cached catalog of cfg's profile, so nothing is fetched while a test runs.
func seedCatalog(t *testing.T, cfg *config.Config, entries ...map[string]any) {
	t.Helper()
	sum := sha256.Sum256([]byte(cfg.GetString(extensionsconfig.CatalogURL)))
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "extensions", "catalogs", hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if entries == nil {
		entries = []map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"entries": entries, "removed": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// entry returns a catalog entry named name in category at tier, runnable here unless platforms names only another system.
func entry(name, category, tier string, platforms ...string) map[string]any {
	made := map[string]any{"name": name, "title": strings.ToUpper(name[:1]) + name[1:], "description": "Sample entry " + name + ".",
		"category": category, "tier": tier, "version": "1.0.0", "repo": "https://example.com/" + name,
		"commit": "0123456789abcdef0123456789abcdef01234567"}
	if len(platforms) > 0 {
		made["platforms"] = platforms
	}
	return made
}

// elsewhere returns a system other than the one the test runs on.
func elsewhere() string {
	if runtime.GOOS == "windows" {
		return "linux"
	}
	return "windows"
}

// place writes an extension folder named name with manifest into the extensions folder of cfg's profile.
func place(t *testing.T, cfg *config.Config, name, manifest string) {
	t.Helper()
	dir := filepath.Join(extensions.Folder(cfg), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestListReportsHowEachExtensionStands verifies the standing of an extension follows the precedence broken, off, safe mode, failed,
// needs values, outdated, running, on, with its words and severity, and that List fills all three for each extension.
func TestListReportsHowEachExtensionStands(t *testing.T) {
	update := &extensionsv1.Available{From: "a", To: "b"}
	cases := []struct {
		name     string
		e        *extensionsv1.Extension
		safe     bool
		standing extensionsv1.Standing
		label    string
		severity extensionsv1.Severity
	}{
		{"broken", &extensionsv1.Extension{Problem: "cannot load", On: true, Failed: "x", Running: true},
			false, extensionsv1.Standing_STANDING_BROKEN, "Broken", extensionsv1.Severity_SEVERITY_BROKEN},
		{"off", &extensionsv1.Extension{Missing: []string{"A"}, Update: update}, true, extensionsv1.Standing_STANDING_OFF, "Off",
			extensionsv1.Severity_SEVERITY_IDLE},
		{"safe mode", &extensionsv1.Extension{On: true, Failed: "x"}, true, extensionsv1.Standing_STANDING_SAFE_MODE, "Safe mode",
			extensionsv1.Severity_SEVERITY_IDLE},
		{"failed", &extensionsv1.Extension{On: true, Failed: "exited", Missing: []string{"A"}}, false,
			extensionsv1.Standing_STANDING_FAILED, "Failed", extensionsv1.Severity_SEVERITY_BROKEN},
		{"needs values", &extensionsv1.Extension{On: true, Missing: []string{"A"}, Update: update, Running: true}, false,
			extensionsv1.Standing_STANDING_NEEDS_VALUES, "Needs values", extensionsv1.Severity_SEVERITY_HEED},
		{"outdated", &extensionsv1.Extension{On: true, Update: update, Running: true}, false, extensionsv1.Standing_STANDING_OUTDATED,
			"Outdated", extensionsv1.Severity_SEVERITY_HEED},
		{"running", &extensionsv1.Extension{On: true, Running: true}, false, extensionsv1.Standing_STANDING_RUNNING, "Running",
			extensionsv1.Severity_SEVERITY_FINE},
		{"on", &extensionsv1.Extension{On: true}, false, extensionsv1.Standing_STANDING_ON, "On", extensionsv1.Severity_SEVERITY_FINE},
	}
	for _, tc := range cases {
		standing := extensions.Standing(tc.e, tc.safe)
		if standing != tc.standing || extensions.Label(standing) != tc.label || extensions.SeverityOf(standing) != tc.severity {
			t.Errorf("%s: standing = (%v, %q, %v), want (%v, %q, %v)", tc.name, standing, extensions.Label(standing),
				extensions.SeverityOf(standing), tc.standing, tc.label, tc.severity)
		}
	}

	cfg, _, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	place(t, cfg, "needy", "name: needy\ntitle: Needy\nversion: 1.0.0\nneeds: [SAMPLE_NEEDY_TOKEN_B15]\n")
	place(t, cfg, "quiet", "name: quiet\ntitle: Quiet\nversion: 1.0.0\n")
	place(t, cfg, "plain", "name: plain\ntitle: Plain\nversion: 1.0.0\n")
	place(t, cfg, "torn", "name: other-name\ntitle: Torn\n")
	for _, name := range []string{"needy", "plain", "torn"} {
		if err := cfg.Set(extensionsconfig.Of(name, extensionsconfig.Enabled), true); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := client.List(t.Context(), &extensionsv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]extensionsv1.Standing{"needy": extensionsv1.Standing_STANDING_NEEDS_VALUES,
		"quiet": extensionsv1.Standing_STANDING_OFF, "plain": extensionsv1.Standing_STANDING_ON, "torn": extensionsv1.Standing_STANDING_BROKEN}
	for _, e := range listed.GetExtensions() {
		standing, known := want[e.GetName()]
		if !known {
			t.Errorf("List has unexpected extension %s", e.GetName())
			continue
		}
		if e.GetStanding() != standing || e.GetStandingLabel() != extensions.Label(standing) || e.GetSeverity() != extensions.SeverityOf(standing) {
			t.Errorf("List %s = (%v, %q, %v), want (%v, %q, %v)", e.GetName(), e.GetStanding(), e.GetStandingLabel(), e.GetSeverity(),
				standing, extensions.Label(standing), extensions.SeverityOf(standing))
		}
	}
	if len(listed.GetExtensions()) != len(want) {
		t.Errorf("List returned %d extensions, want %d", len(listed.GetExtensions()), len(want))
	}
}

// TestListIsOrderedByTitle verifies extensions are listed by title without regard to case, then by name, whatever their folder names,
// both over RPC and in /extensions.
func TestListIsOrderedByTitle(t *testing.T) {
	cfg, _, _, svc, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	place(t, cfg, "zeta", "name: zeta\ntitle: apple\nversion: 1.0.0\n")
	place(t, cfg, "mid", "name: mid\ntitle: banana\nversion: 1.0.0\n")
	place(t, cfg, "alpha", "name: alpha\ntitle: Banana\nversion: 1.0.0\n")
	place(t, cfg, "beta", "name: beta\ntitle: Cherry\nversion: 1.0.0\n")
	listed, err := client.List(t.Context(), &extensionsv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range listed.GetExtensions() {
		names = append(names, e.GetName())
	}
	if want := []string{"zeta", "alpha", "mid", "beta"}; !slices.Equal(names, want) {
		t.Errorf("List order = %v, want %v", names, want)
	}
	said := (&Verbs{service: svc}).list(cfg)
	last := -1
	for _, title := range []string{"**apple**", "**Banana**", "**banana**", "**Cherry**"} {
		at := strings.Index(said, title)
		if at <= last {
			t.Errorf("/extensions lists %s out of title order:\n%s", title, said)
		}
		last = at
	}
}

// TestWatchSkipsAnUnchangedList verifies Watch sends the list on subscribe, sends nothing for a change that leaves the list as it was,
// and sends the list again once it differs.
func TestWatchSkipsAnUnchangedList(t *testing.T) {
	cfg, host, _, _, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	place(t, cfg, "sample", "name: sample\ntitle: Sample\nversion: 1.0.0\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &extensionsv1.WatchRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	sent := make(chan *extensionsv1.ListResponse, 8)
	go func() {
		for {
			listed, err := stream.Receive()
			if err != nil {
				close(sent)
				return
			}
			sent <- listed
		}
	}()
	first := <-sent
	if len(first.GetExtensions()) != 1 || first.GetExtensions()[0].GetOn() {
		t.Fatalf("first Watch message = %v, want sample off", first)
	}
	// Turning an extension off that is already off tells listeners of a change, but the list stays the same.
	if err := host.Turn(cfg, "sample", false); err != nil {
		t.Fatal(err)
	}
	select {
	case again := <-sent:
		t.Errorf("Watch sent an unchanged list again: %v", again)
	case <-time.After(300 * time.Millisecond):
	}
	if err := host.Turn(cfg, "sample", true); err != nil {
		t.Fatal(err)
	}
	select {
	case changed := <-sent:
		if len(changed.GetExtensions()) != 1 || !changed.GetExtensions()[0].GetOn() {
			t.Errorf("Watch message after turning sample on = %v, want sample on", changed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch sent nothing after the list changed")
	}
}

// TestCatalogComesGroupedByShelf verifies the catalog is grouped by category in the order of extensions.Shelves, with installable
// entries first in each category and tier and name order kept inside, over RPC and in /extensions catalog.
func TestCatalogComesGroupedByShelf(t *testing.T) {
	cfg, _, _, svc, client := newExtensionHarness(t)
	seedCatalog(t, cfg, entry("tool-b", "tools", "official"), entry("mem-c", "memory", "community"), entry("web-a", "web", "official"),
		entry("mem-a", "memory", "official"), entry("tool-a", "tools", "official", elsewhere()))
	got, err := client.Catalog(t.Context(), &extensionsv1.CatalogRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got.GetEntries() {
		names = append(names, e.GetName())
	}
	if want := []string{"mem-a", "mem-c", "web-a", "tool-b", "tool-a"}; !slices.Equal(names, want) {
		t.Errorf("Catalog order = %v, want %v", names, want)
	}
	said, err := (&Verbs{service: svc}).catalog(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, heading := range []string{"**Memory**", "**Web**", "**Tools**"} {
		if strings.Count(said, heading) != 1 {
			t.Errorf("/extensions catalog shows %s %d times, want once:\n%s", heading, strings.Count(said, heading), said)
		}
		at := strings.Index(said, heading)
		if at <= last {
			t.Errorf("/extensions catalog shows %s out of shelf order:\n%s", heading, said)
		}
		last = at
	}
}

// TestValidateReportsVerdictAndSortedFindings verifies the verdict (valid, warned, refused) and the order of findings, most serious
// first and in found order within a level, for a report and through Validate.
func TestValidateReportsVerdictAndSortedFindings(t *testing.T) {
	report := &extensions.Report{Findings: []manifests.Finding{
		{File: "a", Level: manifests.Noted, Text: "note one"},
		{File: "a", Level: manifests.Warned, Text: "warn one"},
		{File: "b", Level: manifests.Noted, Text: "note two"},
		{File: "b", Level: manifests.Warned, Text: "warn two"},
	}}
	if got := report.Verdict(); got != extensionsv1.Verdict_VERDICT_WARNED {
		t.Errorf("Verdict with warnings = %v, want WARNED", got)
	}
	var texts []string
	for _, f := range report.Sorted() {
		texts = append(texts, f.Text)
	}
	if want := []string{"warn one", "warn two", "note one", "note two"}; !slices.Equal(texts, want) {
		t.Errorf("Sorted = %v, want %v", texts, want)
	}
	if report.Findings[0].Text != "note one" {
		t.Error("Sorted reordered the report's own findings")
	}
	report.Findings = append(report.Findings, manifests.Finding{File: "c", Level: manifests.Refused, Text: "refused"})
	if got := report.Verdict(); got != extensionsv1.Verdict_VERDICT_REFUSED {
		t.Errorf("Verdict with a refusal = %v, want REFUSED", got)
	}
	if got := report.Sorted()[0].Text; got != "refused" {
		t.Errorf("first sorted finding = %q, want the refusal", got)
	}
	if got := (&extensions.Report{Findings: []manifests.Finding{{Level: manifests.Noted}}}).Verdict(); got != extensionsv1.Verdict_VERDICT_VALID {
		t.Errorf("Verdict with notes alone = %v, want VALID", got)
	}

	cfg, _, _, svc, client := newExtensionHarness(t)
	seedCatalog(t, cfg)
	root := t.TempDir()
	refused, warned := filepath.Join(root, "refused", "clock"), filepath.Join(root, "warned", "clock")
	for dir, manifest := range map[string]string{refused: "name: clock\nadds:\n  tools: [now]\n", warned: "name: clock\n"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for dir, verdict := range map[string]extensionsv1.Verdict{refused: extensionsv1.Verdict_VERDICT_REFUSED,
		warned: extensionsv1.Verdict_VERDICT_WARNED} {
		got, err := client.Validate(t.Context(), &extensionsv1.ValidateRequest{Profile: "default", Path: dir})
		if err != nil {
			t.Fatalf("Validate(%s) error: %v", dir, err)
		}
		if got.GetVerdict() != verdict {
			t.Errorf("Validate(%s) verdict = %v, want %v", dir, got.GetVerdict(), verdict)
		}
		for i := 1; i < len(got.GetFindings()); i++ {
			if got.GetFindings()[i].GetLevel() > got.GetFindings()[i-1].GetLevel() {
				t.Errorf("Validate(%s) findings are not most serious first: %v", dir, got.GetFindings())
				break
			}
		}
		said, err := (&Verbs{service: svc}).Run(t.Context(), cfg, "", "validate "+dir)
		if err != nil {
			t.Fatal(err)
		}
		mark := map[extensionsv1.Verdict]string{extensionsv1.Verdict_VERDICT_REFUSED: "✗", extensionsv1.Verdict_VERDICT_WARNED: "⚠"}[verdict]
		if !strings.HasPrefix(said, mark) {
			t.Errorf("/extensions validate %s = %q, want it to open with %s", dir, said, mark)
		}
	}
}

// TestExtensionsCommandTakesAProfileAndShortcuts verifies /extensions runs against the profile an "@profile" prefix names, and its
// shortcuts: add installs, bare install shows the catalog, bare update checks for updates, pack with a source shows the pack, and a
// catalog name alone previews installing it.
func TestExtensionsCommandTakesAProfileAndShortcuts(t *testing.T) {
	cfg, _, _, svc, _ := newExtensionHarness(t)
	verbs := &Verbs{service: svc}
	ctx := FromSurface(t.Context(), "desktop", false)
	seedCatalog(t, cfg, entry("sample-cat", "tools", "official"), entry("far-cat", "tools", "official", elsewhere()))
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	work := cfg.In("work")
	seedCatalog(t, work)
	place(t, work, "worker", "name: worker\ntitle: Work Sample\nversion: 1.0.0\n")

	said, err := verbs.Run(ctx, cfg, "", "@work list")
	if err != nil || !strings.Contains(said, "Work Sample") {
		t.Errorf("/extensions @work list = %q, %v, want the work profile's extension", said, err)
	}
	if said, err := verbs.Run(ctx, cfg, "", "list"); err != nil || strings.Contains(said, "Work Sample") {
		t.Errorf("/extensions list = %q, %v, want the default profile's extensions alone", said, err)
	}
	if _, err := verbs.Run(ctx, cfg, "", "@missing list"); err == nil {
		t.Error("/extensions @missing list succeeded, want the missing profile refused")
	}
	for _, line := range []string{"install", "add"} {
		if said, err := verbs.Run(ctx, cfg, "", line); err != nil || !strings.Contains(said, "**Sample-cat**") {
			t.Errorf("/extensions %s = %q, %v, want the catalog", line, said, err)
		}
	}
	if said, err := verbs.Run(ctx, cfg, "", "update"); err != nil || !strings.Contains(said, "up to date") {
		t.Errorf("/extensions update = %q, %v, want the updates check", said, err)
	}
	missing := filepath.Join(t.TempDir(), "pack-a.yaml")
	if _, err := verbs.Run(ctx, cfg, "", "pack "+missing); err == nil || strings.Contains(err.Error(), "accepts") {
		t.Errorf("/extensions pack <source> = %v, want the pack shown, which fails only because the file is missing", err)
	}
	for _, line := range []string{"far-cat", "add far-cat"} {
		if _, err := verbs.Run(ctx, cfg, "", line); err == nil || !strings.Contains(err.Error(), "far-cat cannot be installed here") {
			t.Errorf("/extensions %s = %v, want an install preview of the catalog entry", line, err)
		}
	}
	if _, err := verbs.Run(ctx, cfg, "", "nothing-named-this"); err == nil || !strings.Contains(err.Error(), "Unknown /extensions subcommand") {
		t.Errorf("/extensions nothing-named-this = %v, want the unknown subcommand answer", err)
	}
}
