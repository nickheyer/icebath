package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadAndParseTranscriptOutputFormats(t *testing.T) {
	work := t.TempDir()
	input := filepath.Join(work, "utterance-01.wav")
	expectedDefault := filepath.Join(work, "transcript.json")
	stemJSON := filepath.Join(work, "utterance-01.json")
	if err := os.WriteFile(stemJSON, []byte(`{"segments":[{"text":" Hello "},{"text":"world."}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, ok := readTranscriptOutput(work, expectedDefault, input, input, "json")
	if !ok {
		t.Fatal("readTranscriptOutput did not locate <input_stem>.json in work dir")
	}
	if got := parseTranscriptOutput(string(raw), "json"); got != "Hello world." {
		t.Fatalf("parseTranscriptOutput(json segments) = %q, want %q", got, "Hello world.")
	}
	if got := parseTranscriptOutput(`{"text":"  Direct transcript  "}`, "json"); got != "Direct transcript" {
		t.Fatalf("parseTranscriptOutput(json text) = %q, want %q", got, "Direct transcript")
	}

	srt := "1\r\n00:00:00,000 --> 00:00:01,200\r\nAnswer is\r\n\r\n2\r\n00:00:01,200 --> 00:00:02,500\r\n42\r\n"
	if got := parseTranscriptOutput(srt, "srt"); got != "Answer is 42" {
		t.Fatalf("parseTranscriptOutput(srt) = %q, want %q", got, "Answer is 42")
	}

	vtt := "WEBVTT\nKind: captions\n\nNOTE comment block\n\n00:00.000 --> 00:01.500 align:start\n<v Speaker>Good <00:00.500><c>morning</c>\n\n00:01.500 --> 00:03.000\neveryone.\n"
	if got := parseTranscriptOutput(vtt, "vtt"); got != "Good morning everyone." {
		t.Fatalf("parseTranscriptOutput(vtt) = %q, want %q", got, "Good morning everyone.")
	}
}
