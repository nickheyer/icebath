//go:build linux

package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
		[]byte("#!/bin/sh\nexport ICEBATH_HOME='"+dir1+"'\nexec '/usr/bin/icebath' server\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(svdir, "02-plain")
	if err := os.MkdirAll(second, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "run"),
		[]byte("#!/bin/sh\nexport ICEBATH_HOME='"+dir2+"'\nexec '/usr/bin/icebath' server\n"), 0o755); err != nil {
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
