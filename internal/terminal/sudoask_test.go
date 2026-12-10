package terminal

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func asking(t *testing.T) (*Terminal, *config.Config) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &Terminal{sudo: map[string]string{}, asks: newSudoAsks()}, cfg
}

func TestNobodyListeningIsAskedNothing(t *testing.T) {
	term, cfg := asking(t)
	if password := term.AskSudo(context.Background(), cfg, "s1", "apt-get install x", nil); password != "" {
		t.Fatalf("expected empty password with no listeners, got %q", password)
	}
}

func TestAWindowAnswersAndThePasswordIsKeptForTheSession(t *testing.T) {
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil)
	defer stop()
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(context.Background(), cfg, "s1", "apt-get install x", nil) }()
	event := <-events
	if event.Ask.Command != "apt-get install x" || event.Ask.Session != "s1" || event.Ask.Profile != "default" {
		t.Fatalf("unexpected ask event: %+v", event)
	}
	if term.AnswerSudo("work", event.Ask.ID, "hunter2") {
		t.Fatal("listener from another profile answered the ask")
	}
	if !term.AnswerSudo("default", event.Ask.ID, "hunter2") {
		t.Fatal("AnswerSudo returned false for valid ask")
	}
	if password := <-got; password != "hunter2" {
		t.Fatalf("AskSudo() = %q, want hunter2", password)
	}
	if settled := <-events; settled.Settled != event.Ask.ID {
		t.Fatalf("expected Settled event for %s, got %+v", event.Ask.ID, settled)
	}
	if known := term.SudoKnown(cfg, "s1"); known != "hunter2" {
		t.Fatalf("SudoKnown() = %q, want hunter2", known)
	}
	if term.AnswerSudo("default", event.Ask.ID, "again") {
		t.Fatal("AnswerSudo succeeded after ask was resolved")
	}
}

func TestAWindowThatComesLateHearsTheAskThatWaits(t *testing.T) {
	term, cfg := asking(t)
	first, stopFirst := term.SudoAsks("default", nil)
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(context.Background(), cfg, "", "systemctl restart icebath", nil) }()
	asked := <-first
	stopFirst()
	late, stopLate := term.SudoAsks("default", []string{asked.Ask.ID, "gone"})
	defer stopLate()
	if event := <-late; event.Ask.ID != asked.Ask.ID {
		t.Fatalf("late listener received %+v, want ask %s", event, asked.Ask.ID)
	}
	// Stale prompt IDs in shown receive Settled events; active prompts do not.
	if event := <-late; event.Settled != "gone" {
		t.Fatalf("late listener received %+v, want Settled event for gone", event)
	}
	term.AnswerSudo("default", asked.Ask.ID, "")
	if password := <-got; password != "" {
		t.Fatalf("declined ask returned %q, want empty", password)
	}
	if known := term.SudoKnown(cfg, ""); known != "" {
		t.Fatalf("declined ask cached %q", known)
	}
}

func TestTheWaitEndsWithTheWork(t *testing.T) {
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(ctx, cfg, "s1", "make install", nil) }()
	asked := <-events
	cancel()
	if password := <-got; password != "" {
		t.Fatalf("cancelled ask returned %q, want empty", password)
	}
	if settled := <-events; settled.Settled != asked.Ask.ID {
		t.Fatalf("expected Settled event for %s, got %+v", asked.Ask.ID, settled)
	}
}
