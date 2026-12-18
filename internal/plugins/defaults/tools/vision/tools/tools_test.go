package tools

import (
	"slices"
	"testing"
)

// Verify that both vision tools set Preview.Whole so transcript previews retain full card results.
func TestVisionResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	names := []string{Image, Video}
	if len(defs) != len(names) {
		t.Fatalf("Tools() returned %d tools, want %v", len(defs), names)
	}
	for i, def := range defs {
		if p := def.Preview; def.Name != names[i] || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s Preview = %+v, want Whole=true", def.Name, p)
		}
	}
}

// TestMediaPatternsAndTypesRead verifies the attachment handles read from a user message, the URL scheme check on an image source, the
// pixel limit read from a provider refusal, and the MIME type of each supported video extension.
func TestMediaPatternsAndTypesRead(t *testing.T) {
	text := "Look at this\n[Image attached at: /tmp/a.png]\n[The user sent an image, kept at /tmp/b.jpg]"
	var found []string
	for _, pattern := range handles() {
		for _, match := range pattern.FindAllStringSubmatch(text, -1) {
			found = append(found, match[1])
		}
	}
	if !slices.Equal(found, []string{"/tmp/a.png", "/tmp/b.jpg"}) {
		t.Errorf("attachment handles read %q, want /tmp/a.png and /tmp/b.jpg", found)
	}
	for source, want := range map[string]bool{"ftp://host/a.png": true, "file:///tmp/a.png": true, "/tmp/a.png": false, `C:\a.png`: false} {
		if got := scheme().MatchString(source); got != want {
			t.Errorf("scheme matched %q: %v, want %v", source, got, want)
		}
	}
	for message, want := range map[string]string{"Image exceeds the maximum of 8,000 Pixels per side": "8,000", "max 2048px": "2048"} {
		if m := pixelCeiling().FindStringSubmatch(message); m == nil || m[1] != want {
			t.Errorf("pixel limit in %q = %q, want %s", message, m, want)
		}
	}
	for extension, want := range map[string]string{".mp4": "video/mp4", ".avi": "video/mp4", ".mkv": "video/mp4", ".webm": "video/webm",
		".mov": "video/mov", ".mpeg": "video/mpeg", ".mpg": "video/mpeg", ".gif": ""} {
		if got := videoType(extension); got != want {
			t.Errorf("videoType(%q) = %q, want %q", extension, got, want)
		}
	}
}
