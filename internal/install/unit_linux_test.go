//go:build linux

package install

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNoAdviceNamesAnArgumentIcebathDoesNotTake verifies that no sentence or comment of this package, for any system, tells a person to
// run icebath with the word server after it, which the program, taking no arguments, ignores.
func TestNoAdviceNamesAnArgumentIcebathDoesNotTake(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	command := regexp.MustCompile(`(?i)\b(command|start|make|add|run|runs) icebath server\b`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if found := command.Find(data); found != nil {
			t.Errorf("%s says %q, an argument the icebath program does not take", file, found)
		}
	}
}

func TestServiceCommandPreservesUserBusAndSVDIR(t *testing.T) {
	runtime := t.TempDir()
	bus := filepath.Join(runtime, "bus")
	if err := os.WriteFile(bus, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	svdir := filepath.Join(t.TempDir(), "services")
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("SVDIR", svdir)
	t.Setenv("UNRELATED_SECRET_TOKEN", "drop-me")

	cmd := ServiceCommand(t.Context(), "true")
	if !slices.Contains(cmd.Env, "XDG_RUNTIME_DIR="+runtime) {
		t.Errorf("ServiceCommand env missing XDG_RUNTIME_DIR=%s: %v", runtime, cmd.Env)
	}
	if !slices.Contains(cmd.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+bus) {
		t.Errorf("ServiceCommand env missing derived DBUS_SESSION_BUS_ADDRESS: %v", cmd.Env)
	}
	if !slices.Contains(cmd.Env, "SVDIR="+svdir) {
		t.Errorf("ServiceCommand env missing SVDIR=%s: %v", svdir, cmd.Env)
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "UNRELATED_SECRET_TOKEN=") {
			t.Errorf("ServiceCommand env leaked unrelated variable: %s", entry)
		}
	}
}

func TestS6ScannedStateRestartAndScanKindIsolation(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "svc-calls.txt")
	svstat := filepath.Join(bin, "s6-svstat")
	if err := os.WriteFile(svstat, []byte("#!/bin/sh\ncat \"$3/fake-svstat\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := filepath.Join(bin, "s6-svc")
	if err := os.WriteFile(svc, []byte("#!/bin/sh\nprintf '%s %s\\n' \"$1\" \"$2\" >> '"+calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	service := filepath.Join(t.TempDir(), "icebath")
	if err := os.MkdirAll(service, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(service, "fake-svstat"), []byte("true false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := scannedState(t.Context(), S6, service); got != UnitRunning {
		t.Fatalf("scannedState without notification-fd = %q, want %q", got, UnitRunning)
	}
	if err := os.WriteFile(filepath.Join(service, "notification-fd"), []byte("3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := scannedState(t.Context(), S6, service); got != UnitStarting {
		t.Fatalf("scannedState with unready notification-fd = %q, want %q", got, UnitStarting)
	}

	if err := os.WriteFile(filepath.Join(service, "fake-svstat"), []byte("false false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	down := filepath.Join(service, "down")
	if err := os.WriteFile(down, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	u := Unit{
		Supervisor: Supervisor{Kind: S6, Name: filepath.Base(service), Scope: filepath.Dir(service)},
		Owned:      true,
		State:      UnitStopped,
	}
	if err := u.restart(t.Context()); err != nil {
		t.Fatalf("restart stopped s6 service: %v", err)
	}
	if _, err := os.Stat(down); !os.IsNotExist(err) {
		t.Errorf("restart did not clear down file on stopped owned s6 service")
	}
	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(recorded)); got != "-u "+service {
		t.Errorf("stopped s6 restart ran %q, want %q", got, "-u "+service)
	}

	svdir := t.TempDir()
	t.Setenv("SVDIR", svdir)
	dir1 := filepath.Join(t.TempDir(), "s6-home")
	dir2 := filepath.Join(t.TempDir(), "runit-home")
	if err := os.MkdirAll(dir1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(svdir, "01-s6")
	if err := os.MkdirAll(filepath.Join(first, "supervise"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first, "supervise", "status"), []byte("status"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first, "fake-svstat"), []byte("false false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first, "run"),
		[]byte("#!/bin/sh\nexport ICEBATH_HOME='"+dir1+"'\nexec '/usr/bin/icebath'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(svdir, "02-plain")
	if err := os.MkdirAll(second, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "run"),
		[]byte("#!/bin/sh\nexport ICEBATH_HOME='"+dir2+"'\nexec '/usr/bin/icebath'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	foundFirst := scannedUnits(t.Context(), dir1)
	if len(foundFirst) != 1 || foundFirst[0].Kind != S6 || foundFirst[0].Name != "01-s6" {
		t.Fatalf("scannedUnits(dir1) = %+v, want 1 s6 unit named 01-s6", foundFirst)
	}
	foundSecond := scannedUnits(t.Context(), dir2)
	if len(foundSecond) != 1 || foundSecond[0].Kind != Runit || foundSecond[0].Name != "02-plain" {
		t.Fatalf("scannedUnits(dir2) = %+v, want 1 runit unit named 02-plain without kind leakage", foundSecond)
	}
}

func TestEffectiveUnitSettingsFolder(t *testing.T) {
	root := t.TempDir()
	name := "icebath.service"
	high, low := filepath.Join(root, "etc"), filepath.Join(root, "lib")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unitFile := filepath.Join(low, name)
	write(unitFile, "[Service]\nExecStart=/bin/icebath\nEnvironment=ICEBATH_HOME=/inline\n")
	write(filepath.Join(low, name+".d", "20-home.conf"), "[Service]\nEnvironmentFile=/missing\n")
	first := filepath.Join(low, name+".d", "10-home.conf")
	last := filepath.Join(high, name+".d", "20-home.conf")
	write(first, "[Service]\nEnvironmentFile="+filepath.Join(root, "first")+"\n")
	write(last, "[Service]\nEnvironmentFile="+filepath.Join(root, "last")+"\n")
	write(filepath.Join(root, "first"), "ICEBATH_HOME=/first\n")
	want := filepath.Join(root, "last%home")
	write(filepath.Join(root, "last"), "ICEBATH_HOME="+want+"\nPATH=/last/bin\n")
	drops := unitDropIns([]string{high, low}, name)
	if !slices.Equal(drops, []string{first, last}) {
		t.Fatalf("effective drop-ins = %v", drops)
	}
	definition, ok := readUnit(unitFile, drops)
	if !ok {
		t.Fatal("could not read unit")
	}
	var inherited map[string]string
	unit, ok := definition.unit(t.Context(), name, unitFile, true, &inherited)
	if !ok || unit.Folder != want || unit.search != "/last/bin" {
		t.Fatalf("effective folder = %q, PATH = %q, ok = %t", unit.Folder, unit.search, ok)
	}

	// Same-name precedence: an earlier folder (etc) overrides a later folder (share).
	etcDir := filepath.Join(root, "etc-user")
	shareDir := filepath.Join(root, "share-user")
	etcDrop := filepath.Join(etcDir, name+".d", "20-home.conf")
	shareDrop := filepath.Join(shareDir, name+".d", "20-home.conf")
	write(etcDrop, "[Service]\nEnvironment=ICEBATH_HOME=/from-etc\n")
	write(shareDrop, "[Service]\nEnvironment=ICEBATH_HOME=/from-share\n")
	if got := unitDropIns([]string{etcDir, shareDir}, name); !slices.Equal(got, []string{etcDrop}) {
		t.Fatalf("same-name precedence drop-ins = %v, want [%s]", got, etcDrop)
	}

	// Prefix drop-in applies to dashed service names.
	dashed := "icebath-abc.service"
	dashedUnit := filepath.Join(shareDir, dashed)
	write(dashedUnit, "[Service]\nExecStart=/bin/icebath\n")
	prefixEnv := filepath.Join(root, "prefix")
	write(prefixEnv, "ICEBATH_HOME=/prefix\n")
	prefixDrop := filepath.Join(etcDir, "icebath-.service.d", "30-home.conf")
	write(prefixDrop, "[Service]\nEnvironmentFile="+prefixEnv+"\n")
	prefixDrops := unitDropIns([]string{etcDir, shareDir}, dashed)
	if !slices.Equal(prefixDrops, []string{prefixDrop}) {
		t.Fatalf("prefix drop-ins = %v, want [%s]", prefixDrops, prefixDrop)
	}
	prefDef, ok := readUnit(dashedUnit, prefixDrops)
	if !ok {
		t.Fatal("could not read dashed unit")
	}
	prefUnit, ok := prefDef.unit(t.Context(), dashed, dashedUnit, true, &inherited)
	if !ok || prefUnit.Folder != "/prefix" {
		t.Fatalf("prefix drop-in folder = %q, ok = %t, want /prefix", prefUnit.Folder, ok)
	}
}

func TestDropInsFollowSystemdsOrder(t *testing.T) {
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[Service]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// Levels in one folder: full name > longest prefix > shorter prefix > type.
	root := t.TempDir()
	high, low := filepath.Join(root, "high"), filepath.Join(root, "low")
	name := "a-b-c.service"
	full := write(filepath.Join(low, "a-b-c.service.d", "10-x.conf"))
	prefAB := write(filepath.Join(low, "a-b-.service.d", "10-x.conf"))
	prefA := write(filepath.Join(low, "a-.service.d", "10-x.conf"))
	kind := write(filepath.Join(low, "service.d", "10-x.conf"))

	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{full}) {
		t.Fatalf("all levels present = %v, want [%s]", got, full)
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{prefAB}) {
		t.Fatalf("without full level = %v, want [%s]", got, prefAB)
	}
	if err := os.Remove(prefAB); err != nil {
		t.Fatal(err)
	}
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{prefA}) {
		t.Fatalf("without a-b- level = %v, want [%s]", got, prefA)
	}
	if err := os.Remove(prefA); err != nil {
		t.Fatal(err)
	}
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{kind}) {
		t.Fatalf("only type level = %v, want [%s]", got, kind)
	}

	// Higher folder outranks a more specific prefix level in a lower folder.
	full = write(filepath.Join(low, "a-b-c.service.d", "10-x.conf"))
	highPrefA := write(filepath.Join(high, "a-.service.d", "10-x.conf"))
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{highPrefA}) {
		t.Fatalf("folder vs level = %v, want [%s]", got, highPrefA)
	}
	if err := os.Remove(highPrefA); err != nil {
		t.Fatal(err)
	}

	// Type-level drop-in in a higher folder loses to a unit-level drop-in in a lower folder.
	highKind := write(filepath.Join(high, "service.d", "10-x.conf"))
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{full}) {
		t.Fatalf("low unit vs high type = %v, want [%s]", got, full)
	}
	if err := os.Remove(highKind); err != nil {
		t.Fatal(err)
	}

	// Different base names from every level are all returned, sorted by base name.
	bConf := write(filepath.Join(high, "a-.service.d", "20-b.conf"))
	cConf := write(filepath.Join(high, "service.d", "30-c.conf"))
	aConf := write(filepath.Join(low, "a-b-.service.d", "05-a.conf"))
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{aConf, full, bConf, cConf}) {
		t.Fatalf("mixed base names = %v, want [%s %s %s %s]", got, aConf, full, bConf, cConf)
	}

	// A symlink to /dev/null in a higher folder masks the lower folder's file of the same name.
	mask := filepath.Join(high, "a-b-c.service.d", "10-x.conf")
	if err := os.MkdirAll(filepath.Dir(mask), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", mask); err != nil {
		t.Fatal(err)
	}
	if got := unitDropIns([]string{high, low}, name); !slices.Equal(got, []string{aConf, mask, bConf, cConf}) {
		t.Fatalf("masked drop-in = %v, want mask %s in place of %s", got, mask, full)
	}

	// A service name ending with a dash lists its drop-in directory only once.
	dashRoot := t.TempDir()
	dashDrop := write(filepath.Join(dashRoot, "a-.service.d", "10-x.conf"))
	if got := unitDropIns([]string{dashRoot}, "a-.service"); !slices.Equal(got, []string{dashDrop}) {
		t.Fatalf("trailing-dash name drop-ins = %v, want [%s]", got, dashDrop)
	}
}

func TestUnitFoldersFollowSystemdsOrder(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgHome := filepath.Join(root, "config")
	dataHome := filepath.Join(root, "data")
	rt := filepath.Join(root, "runtime")
	for _, d := range []string{home, cfgHome, dataHome, rt} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_CONFIG_DIRS", "/c1:/c2")
	t.Setenv("XDG_DATA_DIRS", "/d1:rel:/d2")
	t.Setenv("XDG_RUNTIME_DIR", rt)

	want := []string{
		filepath.Join(cfgHome, "systemd", "user.control"),
		filepath.Join(rt, "systemd", "user.control"),
		filepath.Join(rt, "systemd", "transient"),
		filepath.Join(rt, "systemd", "generator.early"),
		filepath.Join(cfgHome, "systemd", "user"),
		"/c1/systemd/user",
		"/c2/systemd/user",
		"/etc/systemd/user",
		filepath.Join(rt, "systemd", "user"),
		"/run/systemd/user",
		filepath.Join(rt, "systemd", "generator"),
		filepath.Join(dataHome, "systemd", "user"),
		"/d1/systemd/user",
		"/d2/systemd/user",
		"/usr/local/lib/systemd/user",
		"/usr/lib/systemd/user",
		filepath.Join(rt, "systemd", "generator.late"),
	}
	if got := unitFolders(true); !slices.Equal(got, want) {
		t.Fatalf("unitFolders(true) =\n%v\nwant:\n%v", got, want)
	}

	// Unset XDG variables fall back to systemd defaults.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_DIRS", "")
	t.Setenv("XDG_DATA_DIRS", "")
	defaults := unitFolders(true)
	for _, expected := range []string{
		filepath.Join(home, ".config", "systemd", "user"),
		"/etc/xdg/systemd/user",
		filepath.Join(home, ".local", "share", "systemd", "user"),
		"/usr/local/share/systemd/user",
		"/usr/share/systemd/user",
	} {
		if !slices.Contains(defaults, expected) {
			t.Errorf("default unitFolders(true) missing %q: %v", expected, defaults)
		}
	}

	sys := unitFolders(false)
	if len(sys) == 0 || sys[0] != "/etc/systemd/system.control" || sys[len(sys)-1] != "/run/systemd/generator.late" {
		t.Fatalf("unitFolders(false) bounds unexpected: %v", sys)
	}
	etcIdx := slices.Index(sys, "/etc/systemd/system")
	runIdx := slices.Index(sys, "/run/systemd/system")
	libIdx := slices.Index(sys, "/usr/lib/systemd/system")
	if etcIdx < 0 || runIdx < 0 || libIdx < 0 || !(etcIdx < runIdx && runIdx < libIdx) {
		t.Fatalf("unitFolders(false) order wrong (etc=%d run=%d lib=%d): %v", etcIdx, runIdx, libIdx, sys)
	}
}

func TestTheLastAssignmentDecidesWhetherAUnitIsOpaque(t *testing.T) {
	root := t.TempDir()
	write := func(name, data string) string {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	dynUnit := write("dyn.service", "[Service]\nExecStart=/bin/icebath\nDynamicUser=yes\n")
	dynDrop := write("dyn.conf", "[Service]\nDynamicUser=no\n")
	if def, ok := readUnit(dynUnit, []string{dynDrop}); !ok || def.opaque() {
		t.Fatalf("DynamicUser=yes overridden by DynamicUser=no: ok=%v opaque=%v", ok, def.opaque())
	}

	rootUnit := write("root.service", "[Service]\nExecStart=/bin/icebath\nRootDirectory=/x\n")
	rootDrop := write("root.conf", "[Service]\nRootDirectory=\n")
	if def, ok := readUnit(rootUnit, []string{rootDrop}); !ok || def.opaque() {
		t.Fatalf("RootDirectory=/x cleared by RootDirectory=: ok=%v opaque=%v", ok, def.opaque())
	}

	pamUnit := write("pam.service", "[Service]\nExecStart=/bin/icebath\nPAMName=login\n")
	if def, ok := readUnit(pamUnit, nil); !ok || !def.opaque() {
		t.Fatalf("PAMName=login alone: ok=%v opaque=%v, want opaque=true", ok, def.opaque())
	}
}

func TestUnitMadeAndSystemdUnitsMasking(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(root, "out.txt")
	codeFile := filepath.Join(root, "code.txt")
	script := "#!/bin/sh\ncat '" + outFile + "'\nexit \"$(cat '" + codeFile + "')\"\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	setFake := func(code, body string) {
		t.Helper()
		if err := os.WriteFile(codeFile, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	setFake("0", "LoadState=loaded\nFragmentPath=/a/x.service\nDropInPaths=/b/1.conf \"/c d/2.conf\"\n")
	made, ok := unitMade(t.Context(), true, "x.service")
	if !ok || made.masked || made.fragment != "/a/x.service" || !slices.Equal(made.dropIns, []string{"/b/1.conf", "/c d/2.conf"}) {
		t.Fatalf("unitMade(loaded) = (%+v, %v)", made, ok)
	}

	setFake("0", "LoadState=masked\n")
	made, ok = unitMade(t.Context(), true, "x.service")
	if !ok || !made.masked {
		t.Fatalf("unitMade(masked) = (%+v, %v)", made, ok)
	}

	setFake("0", "LoadState=not-found\n")
	if _, ok := unitMade(t.Context(), true, "x.service"); ok {
		t.Fatal("unitMade(not-found) = true, want false")
	}

	setFake("1", "")
	if _, ok := unitMade(t.Context(), true, "x.service"); ok {
		t.Fatal("unitMade(failed command) = true, want false")
	}

	// An empty file in an earlier folder masks the icebath unit in a later folder.
	cfgHome := filepath.Join(root, "cfg")
	dataHome := filepath.Join(root, "data")
	rt := filepath.Join(root, "rt")
	targetDir := filepath.Join(root, "settings")
	for _, d := range []string{
		filepath.Join(cfgHome, "systemd", "user"),
		filepath.Join(dataHome, "systemd", "user"),
		rt,
		targetDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgHome, "systemd", "user", "icebath-masktest.service"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unitBody := "[Service]\nExecStart=/bin/icebath\nEnvironment=ICEBATH_HOME=" + targetDir + "\n"
	if err := os.WriteFile(filepath.Join(dataHome, "systemd", "user", "icebath-masktest.service"), []byte(unitBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_CONFIG_DIRS", "")
	t.Setenv("XDG_DATA_DIRS", "")
	t.Setenv("XDG_RUNTIME_DIR", rt)

	_, err := systemdUnits(t.Context(), targetDir, true)
	refusal, isRefusal := errors.AsType[*Refusal](err)
	if !isRefusal || refusal.Code != ServiceMasked {
		t.Fatalf("systemdUnits on masked unit = %v, want Refusal with code %q", err, ServiceMasked)
	}
}

func TestEnrollSystemdWritesCgroupReaperAndParsesBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("user systemd unit enroll test requires non-root")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SVDIR", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))

	dir := filepath.Join(root, "settings")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := "/usr/local/bin/icebath"
	unit, _, err := enroll(t.Context(), dir, exe, shape{off: true, stop: defaultStop})
	if err != nil {
		t.Fatalf("enroll failed: %v", err)
	}
	raw, err := os.ReadFile(unit.File)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "ExecStopPost="+cgroupReaper()+"\n") {
		t.Fatalf("generated unit missing ExecStopPost=%s:\n%s", cgroupReaper(), string(raw))
	}
	parsed, ok := readUnit(unit.File, nil)
	if !ok {
		t.Fatalf("readUnit(%s) returned false", unit.File)
	}
	if !parsed.owned || !slices.Equal(parsed.exec, []string{exe}) || parsed.stop != defaultStop {
		t.Fatalf("parsed unit = %+v, want owned=true exec=[%q] stop=%v", parsed, exe, defaultStop)
	}
}

// TestADefinitionThatPassesArgumentsIsFoundAndToldApart verifies that a service command line whose program is icebath is taken as
// one that runs the icebath server whether or not it passes arguments, that the arguments, which icebath ignores, are kept on the unit
// for the report, and that a command line of another program is not taken.
func TestADefinitionThatPassesArgumentsIsFoundAndToldApart(t *testing.T) {
	for _, c := range []struct {
		argv    []string
		serves  bool
		ignored []string
	}{
		{[]string{"/usr/local/bin/icebath"}, true, nil},
		{[]string{"/usr/local/bin/icebath", "server"}, true, []string{"server"}},
		{[]string{"/usr/local/bin/icebath", "-p", "work"}, true, []string{"-p", "work"}},
		{[]string{"/usr/bin/other"}, false, nil},
		{nil, false, nil},
	} {
		if got := serves(c.argv); got != c.serves {
			t.Errorf("serves(%q) = %v, want %v", c.argv, got, c.serves)
		}
		if got := arguments(c.argv); !slices.Equal(got, c.ignored) {
			t.Errorf("arguments(%q) = %q, want %q", c.argv, got, c.ignored)
		}
	}
	argued := Unit{Supervisor: Supervisor{Kind: Systemd, Name: "icebath.service", Scope: "user"}, Program: "/usr/local/bin/icebath",
		Arguments: []string{"server"}, Owned: true}
	if note := argued.argued(); !strings.Contains(note, "starts icebath with the arguments server, which icebath ignores") ||
		!strings.Contains(note, "Install the service again to rewrite it.") {
		t.Fatalf("argued() = %q, want the note that names the arguments and the reinstall", note)
	}
	argued.Owned = false
	if note := argued.argued(); !strings.Contains(note, "Change it where it is defined") {
		t.Fatalf("argued() of a definition icebath did not write = %q, want it changed where it is defined", note)
	}
	if note := (Unit{Program: "/usr/local/bin/icebath", Owned: true}).argued(); note != "" {
		t.Fatalf("argued() without arguments = %q, want none", note)
	}
}

func TestUnitEnvironmentFilesAndSystemManager(t *testing.T) {
	root := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// EnvironmentFile glob matches are applied in lexical order.
	envDir := filepath.Join(root, "env.d")
	write(filepath.Join(envDir, "10.conf"), "ICEBATH_HOME=/first\nPATH=/first/bin\n")
	write(filepath.Join(envDir, "20.conf"), "ICEBATH_HOME=/second\n")
	globUnit := filepath.Join(root, "glob.service")
	write(globUnit, "[Service]\nExecStart=/bin/icebath\nEnvironmentFile="+filepath.Join(envDir, "*.conf")+"\n")
	def, ok := readUnit(globUnit, nil)
	if !ok {
		t.Fatal("readUnit(glob.service) returned false")
	}
	var inherited map[string]string
	u, ok := def.unit(t.Context(), "glob.service", globUnit, true, &inherited)
	if !ok || u.Folder != "/second" || u.search != "/first/bin" {
		t.Fatalf("glob unit = (folder=%q, search=%q, ok=%v), want (/second, /first/bin, true)", u.Folder, u.search, ok)
	}

	// An unmatched required glob rejects the unit, while an optional glob skips it.
	unmatched := filepath.Join(root, "unmatched.service")
	write(unmatched, "[Service]\nExecStart=/bin/icebath\nEnvironment=ICEBATH_HOME=/inline\nEnvironmentFile="+
		filepath.Join(root, "missing", "*.conf")+"\n")
	def, _ = readUnit(unmatched, nil)
	if _, ok := def.unit(t.Context(), "unmatched.service", unmatched, true, &inherited); ok {
		t.Fatal("unmatched required EnvironmentFile glob unexpectedly succeeded")
	}

	// An optional EnvironmentFile skips any load error, including an unreadable directory entry.
	notAFile := filepath.Join(root, "dir-as-env")
	if err := os.MkdirAll(notAFile, 0o700); err != nil {
		t.Fatal(err)
	}
	reqBad := filepath.Join(root, "reqbad.service")
	write(reqBad, "[Service]\nExecStart=/bin/icebath\nEnvironment=ICEBATH_HOME=/inline\nEnvironmentFile="+notAFile+"\n")
	def, _ = readUnit(reqBad, nil)
	if _, ok := def.unit(t.Context(), "reqbad.service", reqBad, true, &inherited); ok {
		t.Fatal("required unreadable EnvironmentFile unexpectedly succeeded")
	}
	optBad := filepath.Join(root, "optbad.service")
	write(optBad, "[Service]\nExecStart=/bin/icebath\nEnvironment=ICEBATH_HOME=/inline\nEnvironmentFile=-"+
		filepath.Join(root, "missing", "*.conf")+"\nEnvironmentFile=-"+notAFile+"\n")
	def, _ = readUnit(optBad, nil)
	u, ok = def.unit(t.Context(), "optbad.service", optBad, true, &inherited)
	if !ok || u.Folder != "/inline" {
		t.Fatalf("optional unreadable EnvironmentFile = (folder=%q, ok=%v), want (/inline, true)", u.Folder, ok)
	}

	// System units consult systemctl show-environment without --user when neither Environment nor EnvironmentFile sets ICEBATH_HOME.
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(root, "systemctl-args.txt")
	sysHome := filepath.Join(root, "system-icebath")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + argsLog + "'\nprintf 'ICEBATH_HOME=%s\\nPATH=/sys/bin\\n' '" + sysHome + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	sysUnit := filepath.Join(root, "system.service")
	write(sysUnit, "[Service]\nUser="+strconv.Itoa(os.Getuid())+"\nExecStart=/bin/icebath\n")
	def, ok = readUnit(sysUnit, nil)
	if !ok {
		t.Fatal("readUnit(system.service) returned false")
	}
	var sysInherited map[string]string
	u, ok = def.unit(t.Context(), "system.service", sysUnit, false, &sysInherited)
	if !ok || u.Folder != sysHome || u.search != "/sys/bin" {
		t.Fatalf("system unit = (folder=%q, search=%q, ok=%v), want (%q, /sys/bin, true)", u.Folder, u.search, ok, sysHome)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(rawArgs)); got != "show-environment" {
		t.Fatalf("system systemctl args = %q, want %q", got, "show-environment")
	}
}
