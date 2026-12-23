package shellpath

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// leftOut is the program left out by the test's installer.
const leftOut = "shellpathtest-program"

// leftOuts declares leftOut, a default program every profile uses until the profile removes it, so a feature would install it on
// demand.
type leftOuts struct{}

func (leftOuts) Packages() []packages.Package {
	return []packages.Package{{Name: leftOut, About: "A program the test's installer leaves out", Feature: "Shell path tests",
		Optional: true, Default: true}}
}

func (leftOuts) Extras() []packages.Extra { return nil }

// uses reports whether the active profile of cfg uses name, and whether the profile removed it.
func uses(t *testing.T, pk *packages.Packages, cfg *config.Config, name string) (used, removed bool) {
	t.Helper()
	listed, err := pk.List(cfg)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(listed, func(p packages.Program) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("the program store does not list %s", name)
	}
	return listed[i].Used, listed[i].Removed
}

// TestSettlingRemovesTheProgramsLeftOutAtInstallOnce verifies that the task an install leaves to the server removes the programs the
// installer was told to leave out from the active profile, so no feature installs them on demand, records the task as done for the
// install and the settings folder, sends the profile's clients one notice, and does nothing when it runs again.
func TestSettlingRemovesTheProgramsLeftOutAtInstallOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(home, "runtime"))
	dir := filepath.Join(home, "settings")
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pk := packages.New(cfg)
	pk.Register(leftOuts{})
	// Programs are looked for on an empty PATH, so the store reads none of the computer's own.
	pk.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": ""} })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}

	// An install by the install script, which was told to leave the program out.
	tree := filepath.Join(home, "install")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := install.WriteStamp(tree, install.Stamp{Method: install.Script, Completed: time.Now(), Without: []string{leftOut}}); err != nil {
		t.Fatal(err)
	}
	stamp, ok := install.ReadStamp(tree)
	if !ok {
		t.Fatal("the test's stamp does not read back")
	}
	program := filepath.Join(tree, install.ProgramName(runtime.GOOS))
	in := install.Install{Program: program, ID: install.IDOf(program), Tree: tree, Stamp: stamp, Method: stamp.Method}
	if !in.Owed(dir, partPrograms) {
		t.Fatal("a fresh install owes the settings folder nothing, want it to owe the programs left out")
	}
	if used, _ := uses(t, pk, cfg, leftOut); !used {
		t.Fatalf("the profile does not use %s before the task runs, want the default program used", leftOut)
	}

	sp := New(cfg, pk)
	t.Cleanup(func() { _ = sp.Close() })
	var told []string
	sp.Telling(func(profile, text string) { told = append(told, profile+": "+text) })
	sp.settle(t.Context(), in)

	if used, removed := uses(t, pk, cfg, leftOut); used || !removed {
		t.Errorf("after the task the profile uses %s = %t and removed it = %t, want it removed and unused", leftOut, used, removed)
	}
	if in.Owed(dir, partPrograms) {
		t.Error("the install still owes the settings folder the programs left out after the task ran")
	}
	if want := []string{profile.Default + ": Removed programs left out at install: " + leftOut + "."}; !slices.Equal(told, want) {
		t.Errorf("the task told %q, want %q", told, want)
	}
	if settling := sp.Settling(); settling != "" {
		t.Errorf("Settling after the task = %q, want nothing", settling)
	}

	// The task is recorded as done, so a second run changes nothing and stays silent.
	sp.settle(t.Context(), in)
	if len(told) != 1 {
		t.Errorf("after running the task twice it told %q, want one notice", told)
	}
}
