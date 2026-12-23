package slash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// refusing offers a delivery target that refuses every delivery for good.
type refusing struct{}

func (refusing) Sources() []runner.Source { return nil }

func (refusing) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "inbox", Title: "Inbox", Rest: "name",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error {
			return runner.Permanent(errors.New("No such inbox."))
		}}}
}

// quiet reports no status.
type quiet struct{}

func (quiet) Sections(context.Context, status.Ask) []status.Section { return nil }

// TestRunsStopsRunsAndResendsAndDropsDeliveries verifies that /runs refuses to stop a run that is not active, lists the deliveries that
// wait or failed with the verb each one takes, sends a failed one again and refuses to drop it, says when no destination is gone, and
// answers an unknown verb with its usage.
func TestRunsStopsRunsAndResendsAndDropsDeliveries(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	t.Cleanup(func() { root.Close() })
	rn := runner.New(root, nil, &sessions.Registry{}, nil)
	rn.Register(refusing{})
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rn.Close() })
	cfg := root.In(profile.Default)
	host := slash.New()
	Viewing(host, rn, quiet{})
	var command slash.Command
	for _, each := range host.Commands(cfg) {
		if each.Name == "runs" {
			command = each
		}
	}
	if command.Run == nil {
		t.Fatal("/runs is not registered")
	}
	runs := func(argument string) (string, error) {
		return command.Run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
	}
	if _, err := runs("stop nothing"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("/runs stop of a run that is not active = %v, want NotFound", err)
	}
	if said, err := runs("deliveries"); err != nil || said != "No delivery waits, failed or may not have arrived." {
		t.Errorf("/runs deliveries with none = %q, %v", said, err)
	}
	settled := make(chan []runner.Sending, 1)
	rn.Send(nil, cfg, "inbox:team", runner.Delivery{Title: "Digest", Text: "The news.", Source: "test"},
		func(sent []runner.Sending) { settled <- sent })
	var failed runner.Sending
	select {
	case sent := <-settled:
		if len(sent) != 1 {
			t.Fatalf("Send settled %d deliveries, want 1", len(sent))
		}
		failed = sent[0]
	case <-time.After(30 * time.Second):
		t.Fatal("the delivery did not settle")
	}
	if failed.State != runner.DeliveryFailed {
		t.Fatalf("the refused delivery settled as %+v, want it failed", failed)
	}
	said, err := runs("deliveries")
	if err != nil || !strings.Contains(said, failed.ID+": Digest to Inbox team, failed after 1 try. No such inbox.") ||
		!strings.Contains(said, "Send it again with /runs resend "+failed.ID+".") {
		t.Errorf("/runs deliveries = %q, %v, want the failed delivery with its resend verb", said, err)
	}
	if _, err := runs("drop " + failed.ID); err == nil {
		t.Error("/runs drop accepted a failed delivery, which only waits for resend")
	}
	if said, err := runs("resend " + failed.ID); err != nil || !strings.HasPrefix(said, "Delivery will retry") {
		t.Errorf("/runs resend of the failed delivery = %q, %v, want it queued again", said, err)
	}
	if said, err := runs("gone"); err != nil || said != "No delivery destination is marked gone." {
		t.Errorf("/runs gone with none = %q, %v", said, err)
	}
	if said, err := runs("frobnicate"); err != nil || !strings.Contains(said, "Unknown /runs command: frobnicate.") {
		t.Errorf("/runs frobnicate = %q, %v, want the usage and the unknown verb", said, err)
	}
	if said, err := runs("help"); err != nil || !strings.HasPrefix(said, "Usage: /runs ") {
		t.Errorf("/runs help = %q, %v, want the usage", said, err)
	}
}
