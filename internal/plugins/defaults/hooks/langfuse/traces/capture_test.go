package traces

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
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

// TestProfileMoveAndDeleteUpdateQueuedTraces verifies Move re-keys queued observations, batches, counts, and open turns to the renamed
// profile, and Delete clears them and subtracts their spans from held.
func TestProfileMoveAndDeleteUpdateQueuedTraces(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	langfuseconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	tr := New(cfg, nil)
	obs := &observation{profile: "a", trace: &trace{sampled: true}, name: "span-1"}
	spoolPath := filepath.Join(spoolFolder(cfg.In("a")), "123-abcd"+spanExt)
	b := &batch{spans: []*tracepb.Span{{Name: "batched-1"}, {Name: "batched-2"}}, file: spoolPath}
	openRoot := &observation{profile: "a", trace: &trace{sampled: true}, name: "turn"}
	openTurn := &turn{profile: "a", root: openRoot, calls: map[string]*observation{}, tools: map[string]*observation{},
		queued: map[string][]*observation{}}

	tr.mu.Lock()
	tr.waiting["a"] = []*observation{obs}
	tr.batches["a"] = []*batch{b}
	tr.counts["a"] = &Counts{Sent: 3}
	tr.turns["t1"] = openTurn
	tr.held = 3
	tr.mu.Unlock()

	tr.Move("a", "b")

	tr.mu.Lock()
	if len(tr.waiting["a"]) != 0 || len(tr.waiting["b"]) != 1 || tr.waiting["b"][0] != obs || obs.profile != "b" {
		t.Fatalf("waiting after Move = (a:%d, b:%v, profile:%q)", len(tr.waiting["a"]), tr.waiting["b"], obs.profile)
	}
	wantSpool := filepath.Join(spoolFolder(cfg.In("b")), "123-abcd"+spanExt)
	if len(tr.batches["a"]) != 0 || len(tr.batches["b"]) != 1 || tr.batches["b"][0].file != wantSpool {
		t.Fatalf("batches after Move = (a:%d, b:%+v), want file %q", len(tr.batches["a"]), tr.batches["b"], wantSpool)
	}
	if tr.counts["a"] != nil || tr.counts["b"] == nil || tr.counts["b"].Sent != 3 {
		t.Fatalf("counts after Move = (a:%v, b:%v), want Sent=3 on b", tr.counts["a"], tr.counts["b"])
	}
	if openTurn.profile != "b" || openRoot.profile != "b" {
		t.Fatalf("open turn profile after Move = (%q, root=%q), want b", openTurn.profile, openRoot.profile)
	}
	tr.mu.Unlock()

	tr.Delete("b")

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.waiting["b"]) != 0 || len(tr.batches["b"]) != 0 || tr.counts["b"] != nil || len(tr.turns) != 0 || tr.held != 0 {
		t.Fatalf("state after Delete = (waiting:%d, batches:%d, counts:%v, turns:%d, held:%d), want all empty/zero",
			len(tr.waiting["b"]), len(tr.batches["b"]), tr.counts["b"], len(tr.turns), tr.held)
	}
}
