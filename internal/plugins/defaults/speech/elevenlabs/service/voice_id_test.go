package service

import "testing"

func TestValidVoiceIDRejectsPathTraversalAndReservedCharacters(t *testing.T) {
	for _, okID := range []string{"21m00Tcm4TlvDq8ikWAM", "voice_a-1", "JBFqnCBsd6RMkjVDRZzb"} {
		if err := validVoiceID(okID); err != nil {
			t.Errorf("validVoiceID(%q) unexpectedly failed: %v", okID, err)
		}
	}
	for _, badID := range []string{"", ".", "..", "../user", "voice/../../v1/user", "voice\\other", "voice?output_format=pcm",
		"voice#frag", "voice%2f..", "voice id", "voice\r\nX-Test:1"} {
		if err := validVoiceID(badID); err == nil {
			t.Errorf("validVoiceID(%q) unexpectedly succeeded", badID)
		}
	}
}
