package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/image/draw"

	imgs "github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// Frame and aggregate pixel limits for animated image validation.
	maxFrames      = 100
	maxFramePixels = 100_000_000
	// floor is the minimum side length in pixels when downscaling.
	floor = 64
	// unsizedSVG is the side of the square an SVG that declares no canvas size is drawn to fit, since renderers otherwise size its
	// canvas to the drawing itself, without bound.
	unsizedSVG = 2048
)

// svgFit returns the rsvg-convert and Inkscape arguments that draw an SVG to fit the unsizedSVG square, or none when the SVG declares
// its canvas size.
func svgFit(sized bool) (rsvg, inkscape []string) {
	if sized {
		return nil, nil
	}
	side := fmt.Sprint(unsizedSVG)
	return []string{"--width=" + side, "--height=" + side, "--keep-aspect-ratio"}, []string{"--export-width=" + side, "--export-height=" + side}
}

// prepError describes an image preparation error returned directly to the model.
type prepError struct{ text string }

func (e *prepError) Error() string { return e.text }

// verbatim returns err unchanged if it is a model-facing prepError or decompression bomb error, or nil otherwise.
func verbatim(err error) error {
	var refused *prepError
	var bomb *imgs.Bomb
	switch {
	case errors.As(err, &refused):
		return refused
	case errors.As(err, &bomb):
		return &prepError{bomb.Error()}
	}
	return nil
}

// sniff detects the image MIME type from magic bytes, verifying PNG chunk completeness.
func sniff(data []byte) string {
	mime := imgs.Sniff(data)
	if mime == "image/png" && pngComplete(data) != nil {
		return ""
	}
	return mime
}

// svg reports whether data starts with an SVG tag.
func svg(data []byte) bool {
	return bytes.Contains(bytes.ToLower(data[:min(len(data), 4096)]), []byte("<svg"))
}

// pngComplete verifies that every PNG chunk through IEND is intact and matches its CRC32 checksum.
func pngComplete(data []byte) error {
	for at := 8; ; {
		if at+12 > len(data) {
			return errors.New("truncated PNG")
		}
		raw := uint64(binary.BigEndian.Uint32(data[at:]))
		if raw > uint64(len(data)-at-12) {
			return errors.New("truncated PNG chunk")
		}
		size := int(raw)
		kind := data[at+4 : at+8]
		if crc32.ChecksumIEEE(data[at+4:at+8+size]) != binary.BigEndian.Uint32(data[at+8+size:]) {
			return fmt.Errorf("broken PNG file (bad checksum in %q)", kind)
		}
		if string(kind) == "IEND" {
			return nil
		}
		at += 12 + size
	}
}

// normalize converts data to a vision-supported format, rasterizing SVGs and transcoding other formats to PNG.
func (r *registrant) normalize(ctx context.Context, call *tools.Call, data []byte, mime string) ([]byte, string, error) {
	if slices.Contains(imgs.Universal, mime) {
		return data, mime, nil
	}
	if mime == "image/svg+xml" {
		sized, err := imgs.InspectSVG(data)
		if err != nil {
			return nil, "", &prepError{"Refused SVG image: " + err.Error()}
		}
		drawn, err := r.rasterize(ctx, call, data, sized)
		return drawn, "image/png", err
	}
	out, err := imgs.PNG(data, mime)
	if err != nil {
		switch told := verbatim(err); {
		case told != nil:
			return nil, "", told
		case mime == "image/heic":
			return nil, "", &prepError{fmt.Sprintf("This is a HEIC/HEIF image (common for iPhone photos), which vision models cannot read directly, and its HEVC payload could not be decoded (%v). Convert the image to PNG/JPEG first and re-run vision_analyze.", err)}
		case mime == "image/avif":
			return nil, "", &prepError{fmt.Sprintf("This is an AVIF image, which vision models cannot read directly, and its AV1 payload could not be decoded (%v). Convert the image to PNG/JPEG first and re-run vision_analyze.", err)}
		}
		return nil, "", &prepError{fmt.Sprintf("Image format %q is not supported by the vision API and could not be converted to PNG. Convert it to PNG or JPEG and try again.", mime)}
	}
	return out, "image/png", nil
}

// rasterize renders an SVG to PNG via rsvg-convert or Inkscape in an isolated temp folder for local profiles, or inside the command
// sandbox whenever the session runs in a hosted or sandboxed backend. An SVG that does not declare its canvas size (sized is false) is
// drawn to fit the unsizedSVG square.
func (r *registrant) rasterize(ctx context.Context, call *tools.Call, data []byte, sized bool) ([]byte, error) {
	if r.inSandbox(call) {
		return r.rasterizeInside(ctx, call, data, sized)
	}
	cfg := call.Env.Config
	dir, err := os.MkdirTemp(terminal.Scratch(cfg.ProfileDir(cfg.Profile())), "icebath-svg-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "image.png")
	env := r.terminal.SessionEnv(cfg, call.SessionID)
	key, _ := terminal.PathKey(env)
	svg := string(data)
	rsvgFit, inkscapeFit := svgFit(sized)
	for _, args := range [][]string{
		slices.Concat([]string{"rsvg-convert", "--no-keep-image-data"}, rsvgFit, []string{"-o", out}),
		slices.Concat([]string{"rsvg-convert"}, rsvgFit, []string{"-o", out}),
		slices.Concat([]string{"inkscape", "--pipe", "--export-type=png"}, inkscapeFit, []string{"--export-filename=" + out}),
	} {
		bin := packages.Which(args[0], env[key])
		if bin == "" {
			continue
		}
		os.Remove(out)
		cmd := exec.Command(bin, args[1:]...)
		cmd.Dir = work
		cmd.Env = proc.Environ(env)
		terminal.NewSession(cmd)
		child, startErr := terminal.Start(cmd, &svg)
		if startErr != nil {
			continue
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			io.Copy(io.Discard, child.Output())
		}()
		exited := make(chan int, 1)
		go func() {
			code, _ := child.Wait(0)
			exited <- code
		}()
		timer := time.NewTimer(30 * time.Second)
		code := -1
		select {
		case code = <-exited:
		case <-timer.C:
			child.KillTree()
			<-exited
		case <-ctx.Done():
			timer.Stop()
			child.KillTree()
			<-exited
			child.Output().Close()
			<-drained
			return nil, ctx.Err()
		}
		timer.Stop()
		child.Output().Close()
		<-drained
		if code == 0 {
			drawn, readErr := readBounded(out, maxMedia)
			if errors.Is(readErr, errMediaTooLarge) {
				return nil, &prepError{"media exceeds size limit"}
			}
			if readErr == nil && len(drawn) > 0 {
				return drawn, nil
			}
		}
	}
	return nil, &prepError{"This is an SVG, which vision models cannot read directly, and no SVG rasterizer is installed (tried rsvg-convert and " +
		"inkscape). Convert the SVG to PNG first, for example by opening it in a browser and taking a screenshot, then re-run vision_analyze on the PNG."}
}

var errMediaTooLarge = errors.New("media exceeds size limit")

// readBounded reads up to limit bytes from path, returning errMediaTooLarge if the file exceeds limit.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errMediaTooLarge
	}
	return data, nil
}

// validate decodes each image frame one at a time, rejecting animations with frame headers exceeding maxFrames or maxFramePixels total
// pixels before decoding any frame.
func validate(data []byte, mime string) error {
	count, pixels := 0, int64(0)
	err := imgs.Verify(data, mime, func(width, height int) error {
		count++
		if count > maxFrames {
			return &prepError{fmt.Sprintf("Image validation rejected animation: frame %d exceeds the maximum %d validated frames.", count, maxFrames)}
		}
		if pixels += int64(width) * int64(height); pixels > maxFramePixels {
			return &prepError{fmt.Sprintf("Image validation rejected animation: aggregate decoded pixel count would reach %d at frame %d, exceeding the maximum %d.", pixels, count, maxFramePixels)}
		}
		return nil
	})
	if err == nil {
		return nil
	}
	if told := verbatim(err); told != nil {
		return told
	}
	return &prepError{"Image could not be fully decoded: " + err.Error()}
}

// crop extracts a full-resolution PNG region from data and returns the clamped top-left offset.
func crop(data []byte, mime string, region any) ([]byte, image.Point, error) {
	invalid := &prepError{"Invalid region: expected [x1, y1, x2, y2] as four numbers (pixel coordinates in the original image)."}
	values, ok := region.([]any)
	if !ok || len(values) != 4 {
		return nil, image.Point{}, invalid
	}
	var box [4]int
	for i, value := range values {
		number, ok := value.(float64)
		if !ok {
			return nil, image.Point{}, invalid
		}
		box[i] = int(number)
	}
	img, err := imgs.Decode(data, mime)
	if err != nil {
		if told := verbatim(err); told != nil {
			return nil, image.Point{}, told
		}
		return nil, image.Point{}, &prepError{"Failed to crop region: " + err.Error()}
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	clamp := func(v, limit int) int { return min(max(v, 0), limit) }
	x1, y1, x2, y2 := clamp(box[0], w), clamp(box[1], h), clamp(box[2], w), clamp(box[3], h)
	if x2 <= x1 || y2 <= y1 {
		return nil, image.Point{}, &prepError{fmt.Sprintf("Invalid region [%d, %d, %d, %d]: crops to zero area after clamping to the image bounds. The image is %dx%d px, so pick x1<x2 and y1<y2 inside [0, 0, %d, %d].",
			box[0], box[1], box[2], box[3], w, h, w, h)}
	}
	part := image.NewNRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	draw.Draw(part, part.Bounds(), img, bounds.Min.Add(image.Pt(x1, y1)), draw.Src)
	var out bytes.Buffer
	if err := png.Encode(&out, part); err != nil {
		return nil, image.Point{}, &prepError{"Failed to crop region: " + err.Error()}
	}
	return out.Bytes(), image.Pt(x1, y1), nil
}

// dimensions returns the image width and height, or false if unreadable.
func dimensions(data []byte, mime string) (int, int, bool) {
	w, h, err := imgs.Size(data, mime)
	return w, h, err == nil
}

// scale records original and downscaled dimensions.
type scale struct {
	from, to image.Point
}

// resize shrinks an image until its data URL fits within budget and longest-side pixel limits, stepping down dimensions and JPEG quality.
func resize(data []byte, mime string, budget, longest int, forceJPEG bool) ([]byte, string, *scale, error) {
	w, h, known := dimensions(data, mime)
	if size(len(data), mime) <= budget && !(longest > 0 && known && max(w, h) > longest) {
		return data, mime, nil, nil
	}
	img, err := imgs.Decode(data, mime)
	if err != nil {
		return data, mime, nil, nil
	}
	keepPNG := mime == "image/png" && !forceJPEG
	qualities, out := []int{0}, "image/png"
	if !keepPNG {
		qualities, out = []int{85, 70, 50}, "image/jpeg"
	}
	original := img.Bounds().Size()
	current := original
	var best []byte
	for step := range 5 {
		if step > 0 {
			next := image.Pt(max(current.X/2, floor), max(current.Y/2, floor))
			if next.X == floor && current.X > 0 {
				next.Y = max(current.Y*floor/current.X, floor)
			} else if next.Y == floor && current.Y > 0 {
				next.X = max(current.X*floor/current.Y, floor)
			}
			if next == current {
				break
			}
			smaller := image.NewNRGBA(image.Rectangle{Max: next})
			draw.CatmullRom.Scale(smaller, smaller.Bounds(), img, img.Bounds(), draw.Src, nil)
			img, current = smaller, next
		}
		fits := longest <= 0 || max(current.X, current.Y) <= longest
		for _, quality := range qualities {
			var encoded bytes.Buffer
			if keepPNG {
				err = png.Encode(&encoded, img)
			} else {
				err = jpeg.Encode(&encoded, opaque(img), &jpeg.Options{Quality: quality})
			}
			if err != nil {
				return nil, "", nil, err
			}
			best = encoded.Bytes()
			if size(len(best), out) <= budget && fits {
				return best, out, shrunk(original, current), nil
			}
		}
	}
	return best, out, shrunk(original, current), nil
}

func shrunk(from, to image.Point) *scale {
	if from == to {
		return nil
	}
	return &scale{from: from, to: to}
}

// opaque flattens alpha channels onto solid RGB pixels for JPEG encoding.
func opaque(img image.Image) image.Image {
	bounds := img.Bounds()
	out := image.NewRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			out.SetRGBA(x, y, color.RGBA{R: c.R, G: c.G, B: c.B, A: 255})
		}
	}
	return out
}

// size returns the encoded data URL byte length for n raw bytes of mime.
func size(n int, mime string) int {
	return len("data:"+mime+";base64,") + base64.StdEncoding.EncodedLen(n)
}

// note formats coordinate-mapping instructions when an image was downscaled or cropped.
func note(s *scale, offset image.Point, cropped bool) string {
	var parts []string
	if s != nil {
		fx, fy := float64(s.from.X)/float64(max(s.to.X, 1)), float64(s.from.Y)/float64(max(s.to.Y, 1))
		sx, sy := fmt.Sprintf("%.2f", fx), fmt.Sprintf("%.2f", fy)
		axes := "any coordinates you report by " + sx
		if sx != sy {
			axes = "any x coordinates you report by " + sx + " and any y coordinates by " + sy
		}
		parts = append(parts, fmt.Sprintf("Image downscaled from %dx%d to %dx%d for vision. Multiply %s to map back to the original image.", s.from.X, s.from.Y, s.to.X, s.to.Y, axes))
	}
	if cropped {
		parts = append(parts, fmt.Sprintf("Analysis was performed on a cropped region of the original image starting at offset (%d, %d). "+
			"Coordinates are relative to that crop origin, so add the offset to map back to the full image.", offset.X, offset.Y))
	}
	return strings.Join(parts, " ")
}
