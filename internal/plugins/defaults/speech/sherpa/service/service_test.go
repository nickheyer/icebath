package service

import (
	"os"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/sentencepiece"
)

func testVocabulary(t *testing.T) *vocabulary {
	t.Helper()
	proc, err := sentencepiece.FromPieces([]sentencepiece.Piece{
		{Text: "<unk>", Score: 0, Kind: sentencepiece.Unknown},
		{Text: "<s>", Score: 0, Kind: sentencepiece.Control},
		{Text: "</s>", Score: 0, Kind: sentencepiece.Control},
		{Text: "\u2581hey", Score: -1, Kind: sentencepiece.Normal},
		{Text: "\u2581nova", Score: -1, Kind: sentencepiece.Normal},
		{Text: "\u2581echo", Score: -1, Kind: sentencepiece.Normal},
	}, sentencepiece.DefaultSpec())
	if err != nil {
		t.Fatal(err)
	}
	return &vocabulary{
		pieces: proc,
		known:  map[string]bool{"\u2581hey": true, "\u2581nova": true, "\u2581echo": true},
		fold:   strings.ToLower,
	}
}

func TestWriteKeywordsDetectsCollisionsAndDeduplicatesSameProfile(t *testing.T) {
	words := testVocabulary(t)
	scratch := t.TempDir()

	// Colliding spellings across different profiles must return an error and remove the temp keywords file.
	_, _, err := writeKeywords("/model", scratch, words, []speech.Phrase{
		{Profile: "work", Phrase: "Hey Nova"},
		{Profile: "personal", Phrase: "hey, nova!"},
	})
	wantErr := `Wake phrases "Hey Nova" and "hey, nova!" sound the same to the keyword model. Give the profiles different wake phrases.`
	if err == nil || err.Error() != wantErr {
		t.Fatalf("writeKeywords(collision) err = %v, want %q", err, wantErr)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("scratch after collision = %v, %v; want temp keywords file removed", entries, err)
	}

	// Colliding spellings for the same profile skip the duplicate line instead of failing.
	path, owners, err := writeKeywords("/model", scratch, words, []speech.Phrase{
		{Profile: "work", Phrase: "Hey Nova"},
		{Profile: "work", Phrase: "hey, nova!"},
		{Profile: "personal", Phrase: "Hey Echo"},
	})
	if err != nil {
		t.Fatalf("writeKeywords(same-profile dup + distinct) failed: %v", err)
	}
	defer os.Remove(path)
	if len(owners) != 2 || owners["hey_nova"] != "work" || owners["hey_echo"] != "personal" {
		t.Fatalf("owners = %v, want hey_nova=work and hey_echo=personal", owners)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("keywords file has %d lines (%q), want 2 without duplicate line", len(lines), string(data))
	}
}
