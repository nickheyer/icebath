package tools

import (
	"reflect"
	"strings"
	"testing"
)

// TestTypeShowsItsCallsMasked verifies that browser_type masks keys and vault passwords in displayed arguments.
func TestTypeShowsItsCallsMasked(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	written := `{"ref": "@e3", "text": "` + key + ` then ` + typedPassword + `"}`
	found := false
	for _, def := range (&registrant{}).Tools() {
		if def.Name != Type {
			if def.Shown != nil {
				t.Errorf("%s unexpectedly sets Shown", def.Name)
			}
			continue
		}
		found = true
		shown := def.ShownArguments(s.cfg, written)
		if def.Shown == nil || strings.Contains(shown, key) || strings.Contains(shown, typedPassword) || !strings.Contains(shown, `"ref":"@e3"`) {
			t.Errorf("browser_type ShownArguments = %s", shown)
		}
	}
	if !found {
		t.Fatal("missing browser_type tool")
	}
}

// TestSnapshotImagesReadAltTextAndAddress verifies that image lines give their alt text and the address on the line after them,
// which ends at the first space.
func TestSnapshotImagesReadAltTextAndAddress(t *testing.T) {
	snapshot := "- img \"A cat\"\n  - /url: https://example.test/cat.png\n- img \"No link\"\n- link \"home\"\n- img \"\"\n" +
		"  - /url:   https://example.test/a.png trailing"
	images, err := snapshotImages(snapshot)
	want := []any{
		map[string]any{"src": "https://example.test/cat.png", "alt": "A cat"},
		map[string]any{"src": "", "alt": "No link"},
		map[string]any{"src": "https://example.test/a.png", "alt": ""},
	}
	if err != nil || !reflect.DeepEqual(images, want) {
		t.Errorf("snapshotImages = %v, %v, want %v", images, err, want)
	}
}

// TestSecretTransportNeedsHTTPSOrLoopback verifies that keys travel only over HTTPS or plain HTTP to a loopback host, and never
// with userinfo or a query.
func TestSecretTransportNeedsHTTPSOrLoopback(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://camofox.example.test":      true,
		"http://localhost:9377":             true,
		"http://LOCALHOST:9377":             true,
		"http://127.0.0.1:9377":             true,
		"http://[::1]:9377":                 true,
		"http://camofox.example.test":       false,
		"https://user@camofox.example.test": false,
		"http://localhost:9377/?k=v":        false,
	} {
		if ok, err := secretTransport(raw); err != nil || ok != want {
			t.Errorf("secretTransport(%q) = %v, %v, want %v", raw, ok, err, want)
		}
	}
}
