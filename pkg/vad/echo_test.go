package vad

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestEcho(t *testing.T) {
	spoken := "The quick brown fox jumps over the lazy dog and then runs away"
	for _, c := range []struct {
		name       string
		transcript string
		spoken     string
		want       bool
	}{
		{"same words in another case and spacing", "hello   THERE", "Hello there", true},
		{"a fragment of the reply", "jumps over the lazy", spoken, true},
		{"a short fragment inside longer speech", "lazy dog", spoken, false},
		{"unrelated words", "zzzz qqqq xxxx", spoken, false},
		{"empty transcript", "", spoken, false},
		{"nothing spoken", "hello there", "", false},
		{"blank transcript", "   \n", spoken, false},
	} {
		if got := Echo(c.transcript, c.spoken, 0); got != c.want {
			t.Errorf("%s: Echo(%q, %q) = %t, want %t", c.name, c.transcript, c.spoken, got, c.want)
		}
	}
	if Echo("hello there", "hello where", 0.99) {
		t.Error("Echo with a similarity of 0.99 matched two different phrases")
	}
}

func TestEchoesKeepsTheNewestText(t *testing.T) {
	e := NewEchoes(10)
	e.Note("abcdefgh")
	if got := e.Text(); got != "abcdefgh " {
		t.Fatalf("Text() = %q, want the note and a space", got)
	}
	e.Note("ij")
	if got := e.Text(); got != "cdefgh ij " {
		t.Fatalf("Text() = %q, want the newest 10 runes", got)
	}
	if !e.Echo("cdefgh ij", 0) {
		t.Fatal("Echo did not match the kept text")
	}
	e.Reset()
	if e.Text() != "" {
		t.Fatal("Reset kept text")
	}
	if NewEchoes(0).keep != EchoKeep {
		t.Fatal("NewEchoes(0) does not keep EchoKeep runes")
	}
}

func TestEchoesIsSafeForConcurrentUse(t *testing.T) {
	e := NewEchoes(500)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				e.Note(strings.Repeat("é", 7))
				e.Echo("ééé", 0)
			}
		})
	}
	wg.Wait()
	if n := utf8.RuneCountInString(e.Text()); n != 500 {
		t.Fatalf("Text() holds %d runes, want the limit of 500", n)
	}
}
