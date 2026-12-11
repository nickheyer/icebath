package server

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/server"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

const (
	// previewCols and previewRows cap every inline preview, whoever asks: past them the reply grows by the cell.
	previewCols = 64
	previewRows = 16
	// cellWidth and cellHeight are the nominal cell size in pixels when the client did not measure its own.
	cellWidth  = 8
	cellHeight = 16
	// cellMost bounds a measured cell side in pixels, so a bogus measurement cannot inflate the decode box and the transmit.
	cellMost = 128
	// sharpness transmits up to this many pixels per nominal cell pixel, so previews stay sharp on high-density cells.
	sharpness = 2
	// renderBytes bounds the image file read for a preview.
	renderBytes = 50 << 20
	// imageBase and imageSpan keep server-chosen kitty image IDs out of the low range clients use for their own images.
	imageBase = 0x8000
	imageSpan = 0xFFFFFF - imageBase
)

// renderable lists the image file extensions previews decode.
var renderable = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tiff", ".tif", ".ico"}

// Render lays out a local image for an inline terminal preview. The mode follows the profile's inline image setting and the client's
// own terminal, never this server's environment, because one server serves many clients.
func (s *service) Render(ctx context.Context, request *generatev1.RenderRequest) (*generatev1.RenderResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	off := &generatev1.RenderResponse{Mode: pictures.Off}
	protocol := strings.ToLower(strings.TrimSpace(request.GetProtocol()))
	mode := renderMode(cfg.GetString(toolsconfig.InlineImages), request.GetGraphics(), protocol)
	path := localImage(request.GetPath())
	cols, rows := min(int(request.GetCols()), previewCols), min(int(request.GetRows()), previewRows)
	if mode == pictures.Off || path == "" || cols < 1 || rows < 1 {
		return off, nil
	}
	// A terminal that takes kitty graphics but does not paint placeholder cells gets the image placed at the cursor over reserved rows.
	placed := mode == pictures.Kitty && protocol == pictures.ProtocolKittyPlaced
	cw, ch := min(int(request.GetCellWidth()), cellMost), min(int(request.GetCellHeight()), cellMost)
	rendered, err := render(path, mode, placed, cols, rows, cw, ch)
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Inline image preview failed")
		return off, nil
	}
	return rendered, nil
}

// renderMode resolves the effective preview mode from the configured setting, whether the client paints into a real terminal, and the
// lowercase graphics protocol the client verified on that terminal. Pinning a protocol in settings opts in to it; automatic follows the
// client.
func renderMode(configured string, graphics bool, protocol string) string {
	mode := strings.ToLower(strings.TrimSpace(configured))
	switch mode {
	case pictures.Off:
		return pictures.Off
	case pictures.Kitty, pictures.Sixel, pictures.ITerm, pictures.Blocks:
	default:
		mode = pictures.Auto
	}
	if mode == pictures.Blocks || !graphics {
		return pictures.Blocks
	}
	if mode != pictures.Auto {
		return mode
	}
	switch protocol {
	case pictures.ProtocolKittyCells, pictures.ProtocolKittyPlaced:
		return pictures.Kitty
	case pictures.ProtocolSixel:
		return pictures.Sixel
	case pictures.ProtocolITerm:
		return pictures.ITerm
	}
	return pictures.Blocks
}

// localImage returns candidate as an existing local image file path, or "" for URLs, data URLs, other files, and missing paths.
func localImage(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || strings.Contains(candidate, "://") || strings.HasPrefix(strings.ToLower(candidate), "data:") {
		return ""
	}
	path := fsx.ExpandHome(candidate)
	if !slices.Contains(renderable, strings.ToLower(filepath.Ext(path))) || !fsx.IsFile(path) {
		return ""
	}
	return path
}

// render decodes the image at path no larger than its preview needs and encodes it for mode on a grid of at most cols by rows cells.
// placed selects a kitty image drawn at the cursor over blank rows instead of one painted under placeholder cells.
func render(path, mode string, placed bool, cols, rows, cw, ch int) (*generatev1.RenderResponse, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > renderBytes {
		return nil, fmt.Errorf("%d bytes is past the preview read limit", info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	w, h, err := pictures.Dimensions(data)
	if err != nil {
		return nil, err
	}
	// Measured cells are real pixels; nominal cells transmit extra pixels so high-density terminals stay sharp.
	scale := 1
	if cw <= 0 || ch <= 0 {
		cw, ch, scale = cellWidth, cellHeight, sharpness
	}
	cols, rows = pictures.Fit(w, h, cols, rows, cw, ch)
	if mode == pictures.Kitty && !placed {
		cols, rows = min(cols, pictures.Diacritics()), min(rows, pictures.Diacritics())
	}
	// Sixel pixels land on the screen one for one, so a sixel image is decoded at the cell box's true size.
	if mode == pictures.Sixel {
		scale = 1
	}
	img, err := pictures.Decode(data, cols*cw*scale, rows*ch*scale)
	if err != nil {
		return nil, err
	}
	iw, ih := img.Rect.Dx(), img.Rect.Dy()
	out := &generatev1.RenderResponse{Mode: mode, Cols: int32(cols), Rows: int32(rows)}
	blank := slices.Repeat([]string{strings.Repeat(" ", cols)}, rows)
	switch {
	case mode == pictures.Kitty && placed:
		out.Transmit, out.Lines = kittyAtCursor(imageID(path, info, cols, rows), pixels(img), iw, ih, cols, rows), blank
	case mode == pictures.Kitty:
		id := imageID(path, info, cols, rows)
		out.Color = fmt.Sprintf("#%06x", id&0xFFFFFF)
		out.Transmit = pictures.KittyTransmit(id, pixels(img), iw, ih, cols, rows)
		out.Lines = pictures.KittyCells(id, cols, rows)
	case mode == pictures.Sixel:
		var b strings.Builder
		for _, tile := range pictures.SixelTiles(pixels(img), iw, ih, cw, ch, 256, 0, 0) {
			b.Write(tile.Data)
		}
		out.Transmit, out.Lines = b.String(), blank
	case mode == pictures.ITerm:
		var encoder pictures.PNGEncoder
		out.Transmit, out.Lines = string(pictures.ITermInline(encoder.EncodeAlpha(pixels(img), iw, ih), cols, rows)), blank
	default:
		out.Lines = pictures.BlockRows(img, cols, rows, cw*scale, ch*scale, color.RGBA{})
		out.Cells = halves(img, cols, rows)
	}
	return out, nil
}

// kittyAtCursor builds the kitty sequence that transmits a w by h straight-alpha RGBA frame as image id and displays it at the cursor,
// stretched over cols by rows cells, without moving the cursor (C=1). The terminal answers nothing (q=2), and the sequence is never
// wrapped for tmux because the client that writes it wraps it for its own multiplexer.
func kittyAtCursor(id uint32, rgba []byte, w, h, cols, rows int) string {
	var comp bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&comp, zlib.BestCompression)
	first, rest := pictures.KittyChunks(pictures.Deflate(&comp, zw, rgba[:w*h*4]), false)
	more := ""
	if len(rest) > 0 {
		more = ",m=1"
	}
	return fmt.Sprintf("\x1b_Ga=T,i=%d,f=32,s=%d,v=%d,c=%d,r=%d,t=d,o=z,q=2,C=1%s;%s\x1b\\%s", id, w, h, cols, rows, more, first, rest)
}

// imageID returns a stable kitty image ID for one file revision and cell grid: re-renders reuse the terminal's copy, an edited file
// gets a new one, and two sizes on screen at once each keep their own placement.
func imageID(path string, info os.FileInfo, cols, rows int) uint32 {
	key := fsx.Resolved(path) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(info.Size(), 10) + ":" +
		strconv.Itoa(cols) + "x" + strconv.Itoa(rows)
	return imageBase + crc32.ChecksumIEEE([]byte(key))%imageSpan
}

// pixels returns img's straight-alpha RGBA bytes as one contiguous w*h*4 buffer.
func pixels(img *image.NRGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if img.Stride == w*4 && len(img.Pix) >= w*h*4 {
		return img.Pix[:w*h*4]
	}
	out := make([]byte, 0, w*h*4)
	for y := range h {
		at := img.PixOffset(img.Rect.Min.X, img.Rect.Min.Y+y)
		out = append(out, img.Pix[at:at+w*4]...)
	}
	return out
}

// halves downscales img to exactly cols by rows half-block cells and returns, per cell row by row, the top then bottom RGBA pixel.
func halves(img *image.NRGBA, cols, rows int) []byte {
	small := pictures.Resampled(img, cols, rows*2)
	out := make([]byte, 0, cols*rows*8)
	for y := 0; y < rows*2; y += 2 {
		for x := range cols {
			top := small.PixOffset(x, y)
			bottom := small.PixOffset(x, y+1)
			out = append(out, small.Pix[top:top+4]...)
			out = append(out, small.Pix[bottom:bottom+4]...)
		}
	}
	return out
}
