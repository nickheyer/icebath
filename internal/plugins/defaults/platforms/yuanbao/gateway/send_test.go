package gateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
	yuanbaoconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
)

// TestShownSizesImagesFromTheirHeaders sends images with boxes that make the AVIF reader panic and a PNG with a header that declares
// 65535x65535 pixels, and expects each uploaded as an image: the AVIF files with no dimensions and the PNG with the ones its header
// gives.
func TestShownSizesImagesFromTheirHeaders(t *testing.T) {
	_, values := served(t)
	cfg := gatewaytest.Config(t, yuanbaoconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bot)
	dir := t.TempDir()
	for _, c := range []struct {
		name          string
		data          []byte
		width, height int64
	}{
		{"broken.avif", imagestest.EmptyPitm(), 0, 0},
		{"wrapped.avif", imagestest.WrappedBox(), 0, 0},
		{"huge.png", imagestest.PNGHeader(65535, 65535), 65535, 65535},
	} {
		path := filepath.Join(dir, c.name)
		if err := os.WriteFile(path, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		parts, err := b.shown(context.Background(), gateway.File{Kind: gateway.Image, Path: path})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(parts) != 1 || parts[0].Type != imagePart || len(parts[0].Content.Images) != 1 {
			t.Fatalf("%s: shown = %+v, want one image element", c.name, parts)
		}
		if shown := parts[0].Content.Images[0]; shown.Width != c.width || shown.Height != c.height {
			t.Errorf("%s: image sized %dx%d, want %dx%d", c.name, shown.Width, shown.Height, c.width, c.height)
		}
	}
}
