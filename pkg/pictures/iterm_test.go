package pictures

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
)

// Verify iTerm2 MultipartFile framing within itermLimit.
func TestITermBytes(t *testing.T) {
	large := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7}, 300_000)
	seq := string(ITermInline(large, 10, 5))
	opening := "\x1b]1337;MultipartFile=inline=1;size=" + strconv.Itoa(len(large)) + ";width=10;height=5;preserveAspectRatio=0;doNotMoveCursor=1\a"
	if !strings.HasPrefix(seq, opening) || !strings.HasSuffix(seq, "\x1b]1337;FileEnd\a") {
		t.Fatalf("multipart framing = %q ... %q", seq[:min(len(seq), 80)], seq[max(len(seq)-20, 0):])
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, opening), "\x1b]1337;FileEnd\a"), "\a")
	var joined strings.Builder
	for _, part := range parts[:len(parts)-1] {
		body, ok := strings.CutPrefix(part, "\x1b]1337;FilePart=")
		if !ok || len(part)+1 > itermLimit {
			t.Fatalf("invalid part len=%d: %q", len(part), part[:min(len(part), 30)])
		}
		joined.WriteString(body)
	}
	if len(parts) < 3 {
		t.Fatalf("got %d parts for %d bytes, want >= 3", len(parts)-1, len(large))
	}
	if back, err := base64.StdEncoding.DecodeString(joined.String()); err != nil || !bytes.Equal(back, large) {
		t.Fatalf("reassembled multipart len = %d, err = %v", len(back), err)
	}
}
