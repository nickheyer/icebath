package tools

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/images"
	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// pathToken is a synthetic 40-character cloud browser path key distinct from a DevTools target ID.
const pathToken = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// endpointSecrets lists synthetic credentials used in endpoint redaction tests.
var endpointSecrets = []string{"key-secret-a", "pass-secret-a", pathToken}

// TestExecConnectFailureShowsNoKey verifies that execSession.connect errors redact query keys, path tokens, and passwords while preserving the host.
func TestExecConnectFailureShowsNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	for _, c := range []struct{ endpoint, host string }{
		{"wss://user-a:pass-secret-a@[::1/devtools/browser/" + pathToken + "?token=key-secret-a", "[::1"},
		{"wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?apiKey=key-secret-a", "cloud.example"},
		{"ws://" + gone + "/devtools/browser/" + pathToken + "?token=key-secret-a", gone},
	} {
		s := &execSession{}
		err := s.connect(context.Background(), none, c.endpoint, r.sayer(cfg))
		if err == nil {
			s.disconnect()
			t.Fatalf("%s: expected connection error", c.host)
		}
		said := err.Error()
		for _, secret := range endpointSecrets {
			if strings.Contains(said, secret) {
				t.Errorf("%s: error leaked secret %s: %s", c.host, secret, said)
			}
		}
		if !strings.Contains(said, c.host) || !strings.HasPrefix(said, "the browser at ") {
			t.Errorf("error missing host %s or expected prefix: %s", c.host, said)
		}
	}
}

// TestShrinkFileRefusesImagesItCannotRead resizes saved screenshots whose boxes make the AVIF reader panic (an empty pitm box, and a
// 64-bit box size that wraps its offset), a PNG whose header declares 65535x65535 pixels and holds no data, and a 15000x15000 PNG whose
// data a decoder with no pixel bound would allocate in full. Each is refused with its file left as it was, and each PNG as an
// *images.Bomb before the Go heap grows by 64 MiB.
func TestShrinkFileRefusesImagesItCannotRead(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"empty-pitm.webp":  imagestest.EmptyPitm(),
		"wrapped-box.avif": imagestest.WrappedBox(),
		"oversized.png":    imagestest.PNGHeader(65535, 65535),
		"bomb.png":         imagestest.PNGBomb(15000, 15000),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := shrinkFile(path, 100)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%s: shrinkFile returned no error", name)
		}
		if filepath.Ext(name) == ".png" {
			if !errors.As(err, new(*images.Bomb)) {
				t.Errorf("%s: shrinkFile returned %v, want *images.Bomb", name, err)
			}
			if grown := after.TotalAlloc - before.TotalAlloc; grown > 64<<20 {
				t.Errorf("%s: shrinkFile allocated %d bytes, want under 64 MiB", name, grown)
			}
		}
		if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, data) {
			t.Errorf("%s: shrinkFile changed the file", name)
		}
	}
}

// TestShrinkFileScalesReadableScreenshots verifies that a valid PNG screenshot is scaled so its longest side fits.
func TestShrinkFileScalesReadableScreenshots(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 400, 200))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := shrinkFile(path, 100); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(data)); err != nil || config.Width != 100 || config.Height != 50 {
		t.Errorf("shrinkFile wrote %+v, %v, want a 100x50 PNG", config, err)
	}
}
