package service

import "testing"

func TestValidVoiceIDRejectsPathTraversalAndReservedCharacters(t *testing.T) {
	for _, okID := range []string{"voice-a1B2c3", "voice_a-1", "sampleVoice0123456789"} {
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
