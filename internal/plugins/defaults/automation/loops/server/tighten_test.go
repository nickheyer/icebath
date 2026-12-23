package server

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify that tightening a session for a shared chat, through the runner as the agent does, clears the writable folders of its loop
// and heartbeat and of the loop an earlier session in its lineage still holds, names every folder it cleared, and keeps each schedule.
func TestTightenedSessionsStopChangingFilesWithoutAsking(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	loops.host.Register(loops)
	site, notes, logs := filepath.Join(t.TempDir(), "site"), filepath.Join(t.TempDir(), "notes"), filepath.Join(t.TempDir(), "logs")
	spec := LoopSpec{Interval: time.Hour, Prompt: "check the queue", Writable: []string{site}}
	if _, err := loops.SetLoop(ctx, cfg, session, spec); err != nil {
		t.Fatal(err)
	}
	if err := loops.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		sets[session].Loop.Awaiting, sets[session].Loop.Claim = true, "claim-a"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := loops.host.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A transcript is continued by the process that runs its session.
	if err := store.Own(ctx, session); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err := store.TranscriptMark(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	next, err := store.Continue(ctx, session, revision, &sessionsv1.Session{},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "so far", Summary: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loops.SetHeartbeat(ctx, cfg, next.GetId(), time.Hour, "look around", []string{notes, logs}); err != nil {
		t.Fatal(err)
	}
	was := *stored(t, loops, cfg, session).Loop
	cleared, err := loops.host.Tighten(ctx, cfg, next.GetId())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{site, notes, logs}
	slices.Sort(want)
	if !slices.Equal(cleared, want) {
		t.Fatalf("Tighten cleared %v, want %v", cleared, want)
	}
	loop, beat := stored(t, loops, cfg, session).Loop, stored(t, loops, cfg, next.GetId()).Heartbeat
	if loop == nil || len(loop.Writable) != 0 || beat == nil || len(beat.Writable) != 0 {
		t.Fatalf("after tightening loop = %+v and heartbeat = %+v, want both kept with no writable folders", loop, beat)
	}
	if loop.Interval != was.Interval || !loop.Next.Equal(was.Next) || loop.Status != was.Status {
		t.Fatalf("loop after tightening = %+v, want the schedule of %+v", loop, was)
	}
	if again, err := loops.host.Tighten(ctx, cfg, next.GetId()); err != nil || len(again) != 0 {
		t.Fatalf("tightening again cleared %v, %v; want nothing", again, err)
	}
}
