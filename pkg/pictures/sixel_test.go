package pictures

import (
	"strings"
	"testing"
)

// TestSixelBytes verifies shared-palette Sixel tiles and tile splitting within terminal limits.
func TestSixelBytes(t *testing.T) {
	// Red over blue (4x6): two-color palette with one band each.
	pixels := make([]byte, 4*6*4)
	for i := 0; i < len(pixels); i += 4 {
		if i < len(pixels)/2 {
			pixels[i], pixels[i+3] = 255, 255
		} else {
			pixels[i+2], pixels[i+3] = 255, 255
		}
	}
	tiles := SixelTiles(pixels, 4, 6, 4, 6, 0, 0, 0)
	if want := "\x1bP0;1;q\"1;1;4;6#0;2;0;0;100#1;2;100;0;0#0!4w$#1!4F\x1b\\"; len(tiles) != 1 || string(tiles[0].Data) != want {
		t.Fatalf("two-color sixel = %v, want %q", tiles, want)
	}
	// 20px wide in 10px cells with max width 10 splits into two column tiles.
	wide := make([]byte, 20*6*4)
	for i := 3; i < len(wide); i += 4 {
		wide[i] = 255
	}
	tiles = SixelTiles(wide, 20, 6, 10, 6, 0, 10, 0)
	if len(tiles) != 2 || tiles[0].Col != 0 || tiles[1].Col != 1 || !strings.Contains(string(tiles[1].Data), "\"1;1;10;6") {
		t.Fatalf("unexpected tiles: %v", tiles)
	}
}
