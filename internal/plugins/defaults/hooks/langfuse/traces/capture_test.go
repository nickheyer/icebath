package traces

import (
	"encoding/base64"
	"strings"
	"testing"

	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
)

// A token of a shape the redaction knows, and the part of it no masked form of it shows: all but its first six and its last four
// characters
var (
	tracedToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	tracedMiddle = tracedToken[6 : len(tracedToken)-4]
)

// A value the profile keeps as its own secret
const ownSecret = "the-profile-keeps-this"

// An image a message carries as a data address
var pictured = "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("the bytes of a picture a session shows"))

// What a capture of the mode sends of a turn, and the capture: a tool call whose arguments use a token and the profile's own secret as
// keys beside safe values, the result of a tool that uses the token as a key, and a message that carries an image
func captured(t *testing.T, mode string) (string, *capturer) {
	t.Helper()
	c := &capturer{mode: mode, chars: 100000, depth: 20, known: []string{ownSecret}, media: true, profile: "default"}
	args := `{"` + tracedToken + `": "indexed", "` + ownSecret + `": "as a key", "note": "kept words", "items": ["safe item"], "count": 12, ` +
		`"said": "` + ownSecret + `"}`
	value := c.value(map[string]any{
		"tool_calls": []any{map[string]any{"id": "call-1", "function": map[string]any{"name": "lookup", "arguments": content{structured(args)}}}},
		"result":     toolOutput{name: "lookup", result: `{"` + tracedToken + `": 7, "status": "done"}`},
		"message":    map[string]any{"role": "user", "content": content{pictured}},
	}, "input")
	return serialized(value), c
}

// Masked content sends no token, whatever key holds it or whether a key is one, and none of the profile's own secrets, while the safe
// values beside them, the numbers and the image, sent as a reference to its upload, stay as they were
func TestMaskedContentSendsNoSecretUnderAnyKey(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureSanitized)
	if strings.Contains(sent, tracedMiddle) || strings.Contains(sent, ownSecret) {
		t.Errorf("masked content sent a secret: %s", sent)
	}
	if len(c.uploads) != 1 {
		t.Fatalf("masked content kept %d uploads of the image, not 1", len(c.uploads))
	}
	for _, kept := range []string{`"indexed"`, `"as a key"`, `"kept words"`, `"safe item"`, `"count":12`, `"done"`, `"call-1"`, `"lookup"`,
		"@@@langfuseMedia:type=image/png|id=" + c.uploads[0].ID + "|source=base64_data_uri@@@"} {
		if !strings.Contains(sent, kept) {
			t.Errorf("masked content lost %s: %s", kept, sent)
		}
	}
}

// Full content sends every text as it was, a token among it, with the profile's own secrets alone masked, in keys too
func TestFullContentMasksOnlyTheProfilesOwnSecrets(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureFull)
	if !strings.Contains(sent, tracedToken) || strings.Contains(sent, ownSecret) {
		t.Errorf("full content did not send the text as it was with the profile's own secrets masked: %s", sent)
	}
	if len(c.uploads) != 1 || !strings.Contains(sent, `"kept words"`) {
		t.Errorf("full content lost the text or the image: %s", sent)
	}
}

// Metadata sends no content, the keys of a tool's result among it: a token a key holds is masked there too, and nothing is uploaded
func TestMetadataSendsNoContent(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureMetadata)
	for _, said := range []string{tracedMiddle, ownSecret, "kept words", "indexed", "done"} {
		if strings.Contains(sent, said) {
			t.Errorf("metadata sent %q: %s", said, sent)
		}
	}
	if len(c.uploads) != 0 || !strings.Contains(sent, `"omitted":true`) || !strings.Contains(sent, `"call-1"`) {
		t.Errorf("metadata did not send what it keeps, or uploaded %d images: %s", len(c.uploads), sent)
	}
}
