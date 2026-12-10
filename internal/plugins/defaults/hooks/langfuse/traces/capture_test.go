package traces

import (
	"encoding/base64"
	"strings"
	"testing"

	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
)

// Sample token matching redaction patterns, plus its hidden middle substring.
var (
	tracedToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	tracedMiddle = tracedToken[6 : len(tracedToken)-4]
)

// Profile-specific secret configured for redaction.
const ownSecret = "profile-secret-value"

// Sample image encoded as a base64 data URI.
var pictured = "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("sample png image bytes"))

// captured runs capturer.value on a synthetic turn payload containing secrets and embedded media.
func captured(t *testing.T, mode string) (string, *capturer) {
	t.Helper()
	c := &capturer{mode: mode, chars: 100000, depth: 20, known: []string{ownSecret}, media: true, profile: "default"}
	args := `{"` + tracedToken + `": "indexed", "` + ownSecret + `": "as a key", "note": "safe text", "items": ["safe item"], "count": 12, ` +
		`"text": "` + ownSecret + `"}`
	value := c.value(map[string]any{
		"tool_calls": []any{map[string]any{"id": "call-1", "function": map[string]any{"name": "lookup", "arguments": content{structured(args)}}}},
		"result":     toolOutput{name: "lookup", result: `{"` + tracedToken + `": 7, "status": "done"}`},
		"message":    map[string]any{"role": "user", "content": content{pictured}},
	}, "input")
	return serialized(value), c
}

// Masked capture mode redacts tokens and profile secrets in keys and values while preserving safe fields and media references.
func TestMaskedContentSendsNoSecretUnderAnyKey(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureSanitized)
	if strings.Contains(sent, tracedMiddle) || strings.Contains(sent, ownSecret) {
		t.Errorf("masked content leaked a secret: %s", sent)
	}
	if len(c.uploads) != 1 {
		t.Fatalf("masked content queued %d image uploads, want 1", len(c.uploads))
	}
	for _, kept := range []string{`"indexed"`, `"as a key"`, `"safe text"`, `"safe item"`, `"count":12`, `"done"`, `"call-1"`, `"lookup"`,
		"@@@langfuseMedia:type=image/png|id=" + c.uploads[0].ID + "|source=base64_data_uri@@@"} {
		if !strings.Contains(sent, kept) {
			t.Errorf("masked content dropped %s: %s", kept, sent)
		}
	}
}

// Full capture mode leaves general tokens unmasked while still redacting profile-owned secrets.
func TestFullContentMasksOnlyTheProfilesOwnSecrets(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureFull)
	if !strings.Contains(sent, tracedToken) || strings.Contains(sent, ownSecret) {
		t.Errorf("full content did not preserve token while masking profile secret: %s", sent)
	}
	if len(c.uploads) != 1 || !strings.Contains(sent, `"safe text"`) {
		t.Errorf("full content dropped text or image upload: %s", sent)
	}
}

// Metadata capture mode omits text and media uploads while redacting tokens embedded in map keys.
func TestMetadataSendsNoContent(t *testing.T) {
	sent, c := captured(t, langfuseconfig.CaptureMetadata)
	for _, redacted := range []string{tracedMiddle, ownSecret, "safe text", "indexed", "done"} {
		if strings.Contains(sent, redacted) {
			t.Errorf("metadata leaked %q: %s", redacted, sent)
		}
	}
	if len(c.uploads) != 0 || !strings.Contains(sent, `"omitted":true`) || !strings.Contains(sent, `"call-1"`) {
		t.Errorf("metadata output missing expected fields or queued %d uploads: %s", len(c.uploads), sent)
	}
}
