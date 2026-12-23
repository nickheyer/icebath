package approvals

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestSessionModeOverridesAndYolo(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: off\n")

	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode = %q, want %q", got, approvalsconfig.Manual)
	}
	if a.Yolo("s") {
		t.Fatal("Yolo = true, want false when session mode is manual")
	}

	a.SetYolo("s", true)
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Off {
		t.Fatalf("EffectiveMode after SetYolo(true) = %q, want %q", got, approvalsconfig.Off)
	}
	if got := a.SessionMode("s"); got != approvalsconfig.Off {
		t.Fatalf("SessionMode after SetYolo(true) = %q, want %q", got, approvalsconfig.Off)
	}

	a.SetYolo("s", false)
	if got := a.SessionMode("s"); got != "" {
		t.Fatalf("SessionMode after SetYolo(false) = %q, want empty", got)
	}

	// Empty session ID returns distinct errors for SetSessionMode vs Skip (T223).
	if _, err := a.SetSessionMode(cfg, "", approvalsconfig.Manual); err == nil || err.Error() != approvalsconfig.NoSessionMode {
		t.Fatalf("SetSessionMode(\"\", manual) err = %v, want %q", err, approvalsconfig.NoSessionMode)
	}
	if _, err := a.Skip(cfg, "", true); err == nil || err.Error() != approvalsconfig.NoSession {
		t.Fatalf("Skip(\"\", true) err = %v, want %q", err, approvalsconfig.NoSession)
	}
}

func TestRestoreSessionModeAndLaunchPrecedence(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: smart\n")
	ctx := context.Background()

	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	a.Release(ctx, "s")
	if got := a.SessionMode("s"); got != "" {
		t.Fatalf("SessionMode after Release = %q, want empty", got)
	}
	if !a.Restore(cfg, "s", approvalsconfig.Manual) {
		t.Fatal("Restore(manual) after Release = false, want true")
	}
	if got := a.SessionMode("s"); got != approvalsconfig.Manual {
		t.Fatalf("SessionMode after Restore = %q, want %q", got, approvalsconfig.Manual)
	}
	if a.Restore(cfg, "s", approvalsconfig.Manual) {
		t.Fatal("second Restore(manual) = true, want false")
	}

	a.Release(ctx, "s")
	if a.Restore(cfg, "s", "never") {
		t.Fatal("Restore(never) = true, want false")
	}
	if got := a.SessionMode("s"); got != "" {
		t.Fatalf("SessionMode after Restore(never) = %q, want empty", got)
	}

	// Restore is ignored when ICEBATH_YOLO_MODE is active for the process.
	t.Setenv("ICEBATH_YOLO_MODE", "1")
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	launchCfg := config.New(dir)
	aLaunch := New(launchCfg, &auxiliary.Auxiliary{}, nil)
	if err := launchCfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := launchCfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if aLaunch.Restore(launchCfg, "s", approvalsconfig.Manual) {
		t.Fatal("Restore under ICEBATH_YOLO_MODE = true, want false")
	}
	if got := aLaunch.SessionMode("s"); got != "" {
		t.Fatalf("SessionMode under ICEBATH_YOLO_MODE = %q, want empty", got)
	}
}

func TestModeSetBeforeLoadWinsOverRestore(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: smart\n")
	var fired []string
	a.OnMode(func(id string) { fired = append(fired, id) })

	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	fired = nil

	if a.Restore(cfg, "s", "") {
		t.Fatal("Restore(\"\") over an already-set mode = true, want false")
	}
	if got := a.SessionMode("s"); got != approvalsconfig.Manual {
		t.Fatalf("SessionMode = %q, want %q", got, approvalsconfig.Manual)
	}
	if !slices.Equal(fired, []string{"s"}) {
		t.Fatalf("OnMode fired %v, want [s]", fired)
	}
}

func TestOnModeHooksFireOnlyOnChange(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: manual\n")
	var fired []string
	a.OnMode(func(id string) { fired = append(fired, id) })

	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fired, []string{"s"}) {
		t.Fatalf("initial manual fired %v, want [s]", fired)
	}
	fired = nil

	// Unchanged mode does not fire hooks.
	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if len(fired) != 0 {
		t.Fatalf("unchanged manual fired %v, want none", fired)
	}

	// manual -> smart fires.
	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fired, []string{"s"}) {
		t.Fatalf("manual->smart fired %v, want [s]", fired)
	}
	fired = nil

	// smart -> "" fires.
	if _, err := a.SetSessionMode(cfg, "s", ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fired, []string{"s"}) {
		t.Fatalf("smart->empty fired %v, want [s]", fired)
	}
	fired = nil

	// Skip fires on change and stays silent when repeated.
	if _, err := a.Skip(cfg, "s", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fired, []string{"s"}) {
		t.Fatalf("Skip(true) fired %v, want [s]", fired)
	}
	fired = nil
	if _, err := a.Skip(cfg, "s", true); err != nil {
		t.Fatal(err)
	}
	if len(fired) != 0 {
		t.Fatalf("repeated Skip(true) fired %v, want none", fired)
	}
}

func TestInheritAndContinuePropagateSessionModes(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: off\n")
	ctx := context.Background()
	var fired []string
	a.OnMode(func(id string) { fired = append(fired, id) })

	// Child takes parent's mode on Inherit.
	if _, err := a.SetSessionMode(cfg, "parent", approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	fired = nil
	a.Inherit("child", "parent")
	if got := a.SessionMode("child"); got != approvalsconfig.Smart {
		t.Fatalf("child mode after Inherit = %q, want %q", got, approvalsconfig.Smart)
	}
	if !slices.Equal(fired, []string{"child"}) {
		t.Fatalf("Inherit fired %v, want [child]", fired)
	}

	// Updating parent reaches child and fires hooks for both.
	fired = nil
	if _, err := a.SetSessionMode(cfg, "parent", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if got := a.SessionMode("child"); got != approvalsconfig.Manual {
		t.Fatalf("child mode after parent->manual = %q, want %q", got, approvalsconfig.Manual)
	}
	if !slices.Contains(fired, "parent") || !slices.Contains(fired, "child") {
		t.Fatalf("parent update fired %v, want both parent and child", fired)
	}

	// Grandchild follows through child.
	a.Inherit("grand", "child")
	if got := a.SessionMode("grand"); got != approvalsconfig.Manual {
		t.Fatalf("grandchild mode = %q, want %q", got, approvalsconfig.Manual)
	}
	if _, err := a.SetSessionMode(cfg, "parent", approvalsconfig.Off); err != nil {
		t.Fatal(err)
	}
	if a.SessionMode("child") != approvalsconfig.Off || a.SessionMode("grand") != approvalsconfig.Off {
		t.Fatalf("child=%q grand=%q after parent->off, want off", a.SessionMode("child"), a.SessionMode("grand"))
	}

	// Setting child's own mode detaches child (and its follower grand) from parent.
	if _, err := a.SetSessionMode(cfg, "child", approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	if got := a.SessionMode("grand"); got != approvalsconfig.Smart {
		t.Fatalf("grand mode after child->smart = %q, want %q", got, approvalsconfig.Smart)
	}
	if _, err := a.SetSessionMode(cfg, "parent", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	if a.SessionMode("child") != approvalsconfig.Smart || a.SessionMode("grand") != approvalsconfig.Smart {
		t.Fatalf("detached child=%q grand=%q changed on parent update", a.SessionMode("child"), a.SessionMode("grand"))
	}

	// Release(parent) leaves follower its current mode.
	a.Inherit("kept", "parent")
	if got := a.SessionMode("kept"); got != approvalsconfig.Manual {
		t.Fatalf("kept mode = %q, want %q", got, approvalsconfig.Manual)
	}
	a.Release(ctx, "parent")
	if got := a.SessionMode("kept"); got != approvalsconfig.Manual {
		t.Fatalf("kept mode after Release(parent) = %q, want %q", got, approvalsconfig.Manual)
	}

	// Continue transfers parent's mode to next, fires hook for next, and re-parents followers to next.
	if _, err := a.SetSessionMode(cfg, "prev", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	a.Inherit("sub", "prev")
	fired = nil
	a.Continue("prev", "next", "compaction")
	if got := a.SessionMode("next"); got != approvalsconfig.Manual {
		t.Fatalf("next mode after Continue = %q, want %q", got, approvalsconfig.Manual)
	}
	if !slices.Equal(fired, []string{"next"}) {
		t.Fatalf("Continue fired %v, want [next]", fired)
	}
	if _, err := a.SetSessionMode(cfg, "next", approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	if got := a.SessionMode("sub"); got != approvalsconfig.Smart {
		t.Fatalf("sub mode after next->smart = %q, want %q", got, approvalsconfig.Smart)
	}
}

func TestModeKeptTexts(t *testing.T) {
	_, cfg, _ := approving(t, "")
	cases := []struct {
		mode, want string
	}{
		{approvalsconfig.Off, SkipKept()},
		{approvalsconfig.Manual, "This session still uses Always."},
		{approvalsconfig.Smart, "This session still uses Smart."},
		{"", ""},
	}
	for _, c := range cases {
		if got := ModeKept(cfg, c.mode); got != c.want {
			t.Errorf("ModeKept(%q) = %q, want %q", c.mode, got, c.want)
		}
	}
}

func TestGoverningFollowsLeaseSessionMode(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg, _ := approving(t, "approvals:\n  mode: smart\n")
	lease := a.Acquire("parent")
	defer lease.Release()

	child := Context{Session: "child", Config: cfg, Lease: lease}
	if got := a.Governing(child); got != approvalsconfig.Smart {
		t.Fatalf("Governing before parent change = %q, want %q", got, approvalsconfig.Smart)
	}
	if _, err := a.SetSessionMode(cfg, "parent", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	// The child's own session still inherits profile smart, while Governing follows the parent lease.
	if got := a.EffectiveMode(cfg, "child"); got != approvalsconfig.Smart {
		t.Fatalf("EffectiveMode(child) = %q, want %q", got, approvalsconfig.Smart)
	}
	if got := a.Governing(child); got != approvalsconfig.Manual {
		t.Fatalf("Governing after parent->manual = %q, want %q", got, approvalsconfig.Manual)
	}

	// Continuation transfers both the parent's mode and the child's lease to the next session.
	a.Continue("parent", "next", "compaction")
	if _, err := a.SetSessionMode(cfg, "next", approvalsconfig.Off); err != nil {
		t.Fatal(err)
	}
	if got := a.Governing(child); got != approvalsconfig.Off {
		t.Fatalf("Governing after Continue and next->off = %q, want %q", got, approvalsconfig.Off)
	}
}
