//go:build linux

package install

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestServiceHomesFindsXDGDataPrefixAndTypeDropIns(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgHome := filepath.Join(root, "xdg-config")
	dataHome := filepath.Join(root, "xdg-data")
	rt := filepath.Join(root, "runtime")
	for _, d := range []string{home, cfgHome, dataHome, rt} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dataUnitHome := filepath.Join(root, "homes", "from-data-unit")
	prefixDropHome := filepath.Join(root, "homes", "from-prefix-dropin")
	typeDropHome := filepath.Join(root, "homes", "from-type-dropin")

	// Case 1: ICEBATH_HOME set only in <XDG_DATA_HOME>/systemd/user/icebath-abc.service.
	write(filepath.Join(dataHome, "systemd", "user", "icebath-abc.service"),
		"[Service]\nExecStart=/usr/bin/icebath server\nEnvironment=ICEBATH_HOME="+dataUnitHome+"\n")

	// Case 2: ICEBATH_HOME set only in a prefix drop-in for a unit living in <XDG_DATA_HOME>/systemd/user/.
	write(filepath.Join(dataHome, "systemd", "user", "icebath-pref.service"),
		"[Service]\nExecStart=/usr/bin/icebath server\n")
	write(filepath.Join(cfgHome, "systemd", "user", "icebath-.service.d", "10-home.conf"),
		"[Service]\nEnvironment=ICEBATH_HOME="+prefixDropHome+"\n")

	// Case 3: ICEBATH_HOME set only in <XDG_CONFIG_HOME>/systemd/user/service.d/10-home.conf.
	write(filepath.Join(dataHome, "systemd", "user", "other.service"),
		"[Service]\nExecStart=/usr/bin/icebath server\n")
	write(filepath.Join(cfgHome, "systemd", "user", "service.d", "10-home.conf"),
		"[Service]\nEnvironment=ICEBATH_HOME="+typeDropHome+"\n")

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_CONFIG_DIRS", "")
	t.Setenv("XDG_DATA_DIRS", "")
	t.Setenv("XDG_RUNTIME_DIR", rt)
	t.Setenv("ICEBATH_HOME", "")

	got := serviceHomes(nil)
	for _, want := range []string{dataUnitHome, prefixDropHome, typeDropHome} {
		if !slices.Contains(got, want) {
			t.Errorf("serviceHomes(nil) = %q, missing %q", got, want)
		}
	}

	// A unit below a protected folder is skipped.
	protected := serviceHomes([]string{dataHome})
	if slices.Contains(protected, dataUnitHome) {
		t.Errorf("serviceHomes([dataHome]) unexpectedly read protected unit: %q", protected)
	}
}
