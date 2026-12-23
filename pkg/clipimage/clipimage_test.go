package clipimage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gen2brain/avif"
	"golang.org/x/image/bmp"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// samples returns a small test PNG and matching BMP.
func samples(t *testing.T) ([]byte, []byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Set(1, 1, color.RGBA{R: 200, A: 255})
	var p, b bytes.Buffer
	if err := png.Encode(&p, img); err != nil {
		t.Fatal(err)
	}
	if err := bmp.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return p.Bytes(), b.Bytes()
}

// script mocks Runner invocations and records executed commands.
type script struct {
	runs  [][]string
	reply func(argv []string) (Output, error)
}

func (s *script) run(_ context.Context, argv []string, _ time.Duration) (Output, error) {
	s.runs = append(s.runs, slices.Clone(argv))
	return s.reply(argv)
}

func said(text string) (Output, error) { return Output{Stdout: []byte(text)}, nil }

func failed() (Output, error) { return Output{Code: 1}, nil }

func missing() (Output, error) { return Output{}, &exec.Error{Name: "x", Err: exec.ErrNotFound} }

func joined(argv []string) string { return strings.Join(argv, " ") }

func TestSourcesOfEachSystem(t *testing.T) {
	cases := []struct {
		sys  System
		want []string
	}{
		{System{OS: "darwin"}, []string{"pngpaste", "osascript"}},
		{System{OS: "windows"}, []string{"powershell"}},
		{System{OS: "linux", WSL: true, Wayland: true, X11: true}, []string{"powershell.exe", "wl-paste", "xclip"}},
		{System{OS: "linux", Wayland: true}, []string{"wl-paste", "xclip"}},
		{System{OS: "linux", X11: true}, []string{"xclip"}},
		{System{OS: "linux", Termux: true}, nil},
	}
	for _, c := range cases {
		if got := Sources(c.sys); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.sys, got, c.want)
		}
	}
}

func TestPngpasteSavesAndAnEmptyFileIsNone(t *testing.T) {
	picture, _ := samples(t)
	s := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "pngpaste" {
			if err := os.WriteFile(argv[1], picture, 0o600); err != nil {
				t.Fatal(err)
			}
			return Output{}, nil
		}
		return failed()
	}}
	img, err := Read(context.Background(), System{OS: "darwin"}, s.run)
	if err != nil || !bytes.Equal(img.PNG, picture) || img.From != "pngpaste" || img.Width != 3 || img.Height != 2 {
		t.Fatalf("%v %+v", err, img)
	}
	empty := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "pngpaste" {
			os.WriteFile(argv[1], nil, 0o600)
			return Output{}, nil
		}
		return said("«class ut16», «class utf8»")
	}}
	if _, err := Read(context.Background(), System{OS: "darwin"}, empty.run); !errors.Is(err, ErrNone) {
		t.Fatalf("empty file should not be accepted: %v", err)
	}
}

func TestOsascriptBitmapAndItsFailure(t *testing.T) {
	picture, _ := samples(t)
	for _, reply := range []string{"", "fail"} {
		s := &script{reply: func(argv []string) (Output, error) {
			switch {
			case argv[0] == "pngpaste":
				return missing()
			case argv[2] == "clipboard info":
				return said("«class PNGf», «class ut16»")
			}
			if !strings.Contains(argv[2], "as «class PNGf»") || !strings.Contains(argv[2], "with write permission") {
				t.Fatalf("script %q", argv[2])
			}
			dest := strings.Split(strings.Split(argv[2], "POSIX file \"")[1], "\"")[0]
			os.WriteFile(dest, picture, 0o600)
			return said(reply)
		}}
		img, err := Read(context.Background(), System{OS: "darwin"}, s.run)
		if reply == "" && (err != nil || img.From != "osascript") {
			t.Fatalf("bitmap: %v %+v", err, img)
		}
		if reply == "fail" && !errors.Is(err, ErrNone) {
			t.Fatalf("expected ErrNone on script failure, got: %v", err)
		}
	}
}

func TestOnlyCopiedImageFilesAreClipboardImages(t *testing.T) {
	picture, _ := samples(t)
	for name, want := range map[string]bool{"shot.png": true, "notes.txt": false} {
		src := filepath.Join(t.TempDir(), name)
		os.WriteFile(src, picture, 0o600)
		s := &script{reply: func(argv []string) (Output, error) {
			switch {
			case argv[0] == "pngpaste":
				return missing()
			case argv[2] == "clipboard info":
				return said("«class furl», 28")
			case strings.Contains(argv[2], "«class furl»"):
				return said(src + "\n")
			}
			return failed()
		}}
		img, err := Read(context.Background(), System{OS: "darwin"}, s.run)
		if got := err == nil && bytes.Equal(img.PNG, picture); got != want {
			t.Fatalf("%s: %v %v", name, err, got)
		}
	}
}

func TestWSLStrategiesInTurnAndStrictBase64(t *testing.T) {
	picture, _ := samples(t)
	encoded := base64.StdEncoding.EncodeToString(picture) + "\n"
	replies := []func() (Output, error){failed, failed, func() (Output, error) { return said(encoded) }}
	s := &script{reply: func(argv []string) (Output, error) {
		if argv[0] != "powershell.exe" || !slices.Equal(argv[1:4], []string{"-NoProfile", "-NonInteractive", "-Command"}) {
			return missing()
		}
		reply := replies[0]
		replies = replies[1:]
		return reply()
	}}
	img, err := Read(context.Background(), System{OS: "linux", WSL: true}, s.run)
	if err != nil || !bytes.Equal(img.PNG, picture) || len(s.runs) != 3 || !strings.Contains(s.runs[2][4], "FileDropList") {
		t.Fatalf("%v, %d runs", err, len(s.runs))
	}
	bad := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "powershell.exe" {
			return said("not-valid-base64!!!")
		}
		return missing()
	}}
	if _, err := Read(context.Background(), System{OS: "linux", WSL: true}, bad.run); !errors.Is(err, ErrNone) {
		t.Fatalf("expected ErrNone on invalid base64, got: %v", err)
	}
}

func TestWindowsFindsAPowerShellThatAnswers(t *testing.T) {
	picture, _ := samples(t)
	s := &script{reply: func(argv []string) (Output, error) {
		switch {
		case argv[0] == "powershell":
			return missing()
		case joined(argv) == "pwsh -NoProfile -NonInteractive -Command echo ok":
			return said("ok\n")
		case argv[0] == "pwsh":
			return said(base64.StdEncoding.EncodeToString(picture))
		}
		return missing()
	}}
	img, err := Read(context.Background(), System{OS: "windows"}, s.run)
	if err != nil || img.From != "powershell" || !strings.Contains(s.runs[2][4], "System.Windows.Forms") {
		t.Fatalf("%v %v", err, s.runs)
	}
}

func TestWaylandTypesAndPreference(t *testing.T) {
	for listed, want := range map[string]string{"image/png\ntext/plain\n": "image/png", "text/html\nimage/bmp\n": "image/bmp",
		"text/plain\ntext/html\n": "", "image/bmp\nimage/png\ntext/plain\n": "image/png", "text/plain\nimage/tiff\n": "image/tiff",
		"image/avif\nimage/webp\n": "image/webp", "image/svg+xml\n": ""} {
		if got := Preferred(listed); got != want {
			t.Errorf("%q: %q, want %q", listed, got, want)
		}
	}
	_, picture := samples(t)
	s := &script{reply: func(argv []string) (Output, error) {
		switch joined(argv) {
		case "wl-paste --list-types":
			return said("text/html\nimage/bmp\n")
		case "wl-paste --type image/bmp":
			return Output{Stdout: picture}, nil
		}
		return missing()
	}}
	img, err := Read(context.Background(), System{OS: "linux", Wayland: true}, s.run)
	if err != nil || !bytes.HasPrefix(img.PNG, signature) || img.Width != 3 {
		t.Fatalf("BMP conversion to PNG failed: %v %+v", err, img)
	}
}

func TestX11TargetsAndAFailedExtraction(t *testing.T) {
	picture, _ := samples(t)
	for _, breaks := range []bool{false, true} {
		s := &script{reply: func(argv []string) (Output, error) {
			switch joined(argv) {
			case "xclip -selection clipboard -t TARGETS -o":
				return said("TARGETS\nimage/png\ntext/plain\n")
			case "xclip -selection clipboard -t image/png -o":
				if breaks {
					return Output{}, errors.New("pipe broke")
				}
				return Output{Stdout: picture}, nil
			}
			return missing()
		}}
		img, err := Read(context.Background(), System{OS: "linux", X11: true}, s.run)
		if !breaks && (err != nil || img.From != "xclip") || breaks && !errors.Is(err, ErrNone) {
			t.Fatalf("breaks %v: %v", breaks, err)
		}
	}
}

func TestLinuxGoesOnToTheNextDisplay(t *testing.T) {
	picture, _ := samples(t)
	s := &script{reply: func(argv []string) (Output, error) {
		switch {
		case argv[0] == "powershell.exe":
			return failed()
		case argv[0] == "wl-paste":
			return said("text/plain\n")
		case joined(argv) == "xclip -selection clipboard -t TARGETS -o":
			return said("image/png\n")
		case argv[0] == "xclip":
			return Output{Stdout: picture}, nil
		}
		return missing()
	}}
	img, err := Read(context.Background(), System{OS: "linux", WSL: true, Wayland: true}, s.run)
	if err != nil || img.From != "xclip" || s.runs[0][0] != "powershell.exe" {
		t.Fatalf("%v %v", err, s.runs)
	}
}

func TestImageMagickWhenTheDecodersFail(t *testing.T) {
	picture, _ := samples(t)
	odd := []byte("not an image any decoder reads")
	if _, err := Made(context.Background(), nil, odd); err == nil {
		t.Fatal("expected error for unreadable image")
	}
	refused := &script{reply: func([]string) (Output, error) { return failed() }}
	// Windows has no ImageMagick convert, only its own disk converter under that name.
	want := []string{"magick", "convert"}
	if runtime.GOOS == "windows" {
		want = want[:1]
	}
	_, err := Made(context.Background(), refused.run, odd)
	var ran []string
	for _, argv := range refused.runs {
		ran = append(ran, argv[0])
	}
	if err == nil || !slices.Equal(ran, want) {
		t.Fatalf("%v %v", err, refused.runs)
	}
	converts := &script{reply: func(argv []string) (Output, error) {
		os.WriteFile(strings.TrimPrefix(argv[2], "png:"), picture, 0o600)
		return Output{}, nil
	}}
	if img, err := Made(context.Background(), converts.run, odd); err != nil || !bytes.Equal(img.PNG, picture) {
		t.Fatalf("%v", err)
	}
}

// header constructs a minimal PNG header with the given dimensions.
func header(width, height uint32) []byte {
	var out bytes.Buffer
	out.Write(signature)
	data := make([]byte, 13)
	binary.BigEndian.PutUint32(data[0:], width)
	binary.BigEndian.PutUint32(data[4:], height)
	data[8], data[9] = 8, 6
	chunk := append([]byte("IHDR"), data...)
	binary.Write(&out, binary.BigEndian, uint32(len(data)))
	out.Write(chunk)
	binary.Write(&out, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	return out.Bytes()
}

func TestBounds(t *testing.T) {
	if _, err := Made(context.Background(), nil, header(20000, 20000)); err == nil || !strings.Contains(err.Error(), "20000 by 20000") {
		t.Fatalf("too many pixels: %v", err)
	}
	big := append(header(10, 10), make([]byte, MaxBytes)...)
	if _, err := Made(context.Background(), nil, big); err == nil || !strings.Contains(err.Error(), "image limit") {
		t.Fatalf("too large: %v", err)
	}
	// Minimal GIF header exceeding MaxPixels; must fail before decoding pixel data.
	gif := append([]byte("GIF89a"), 0x20, 0x4e, 0x20, 0x4e, 0, 0, 0)
	if _, err := Made(context.Background(), nil, gif); err == nil || !strings.Contains(err.Error(), "20000 by 20000") {
		t.Fatalf("too many pixels before decoding: %v", err)
	}
}

func TestBlockerOfEachSystem(t *testing.T) {
	has := func(installed ...string) func(string) bool {
		return func(program string) bool { return slices.Contains(installed, program) }
	}
	if err := Blocker(System{OS: "darwin"}, has()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sys     System
		program string
	}{
		{System{OS: "windows"}, "PowerShell"},
		{System{OS: "linux", Wayland: true, X11: true}, "wl-paste"},
		{System{OS: "linux", X11: true}, "xclip"},
	}
	for _, c := range cases {
		lack, ok := errors.AsType[*Missing](Blocker(c.sys, has()))
		if !ok || lack.Program != c.program || !strings.Contains(lack.Remedy(), "paste or drop") {
			t.Errorf("%+v: %v", c.sys, lack)
		}
	}
	if err := Blocker(System{OS: "linux", Wayland: true}, has("wl-paste")); err != nil {
		t.Fatal(err)
	}
	// When WSL cannot launch powershell.exe, fall back to Wayland or X11.
	if err := Blocker(System{OS: "linux", WSL: true, Wayland: true}, has("wl-paste")); err != nil {
		t.Fatal(err)
	}
	if lack, ok := errors.AsType[*Missing](Blocker(System{OS: "linux", WSL: true, X11: true}, has())); !ok || lack.Program != "xclip" {
		t.Errorf("WSL with an X11 display: %v", lack)
	}
	for _, sys := range []System{{OS: "linux", Remote: true}, {OS: "linux", Contained: true}, {OS: "linux", Termux: true},
		{OS: "linux", WSL: true}, {OS: "linux"}} {
		if _, ok := errors.AsType[*Unreachable](Blocker(sys, has())); !ok {
			t.Errorf("%+v unexpectedly reported reachable desktop", sys)
		}
	}
}

// TestReadEndsWithTheCallersContext verifies a read whose caller gave up ends with the caller's error, never with a timeout it did not
// reach.
func TestReadEndsWithTheCallersContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &script{reply: func([]string) (Output, error) { return failed() }}
	if _, err := Read(ctx, System{OS: "linux", X11: true}, s.run); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read with an ended context = %v, want context.Canceled", err)
	}
}

// TestHasFindsAnImageOfAnyTypeWithoutReadingIt verifies Has asks each source Read uses whether it holds an image of any type, so an
// image Read cannot take still counts, and never extracts one.
func TestHasFindsAnImageOfAnyTypeWithoutReadingIt(t *testing.T) {
	picture, _ := samples(t)
	copied := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(copied, picture, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		sys   System
		reply func(argv []string) (Output, error)
		want  bool
	}{
		{"mac bitmap", System{OS: "darwin"}, func(argv []string) (Output, error) {
			if argv[0] == "osascript" && argv[2] == "clipboard info" {
				return said("«class PNGf», «class ut16»")
			}
			return failed()
		}, true},
		{"mac copied image file", System{OS: "darwin"}, func(argv []string) (Output, error) {
			switch {
			case argv[0] != "osascript":
				return failed()
			case argv[2] == "clipboard info":
				return said("«class furl», 28")
			}
			return said(copied + "\n")
		}, true},
		{"mac text", System{OS: "darwin"}, func([]string) (Output, error) { return said("«class ut16», «class utf8»") }, false},
		{"windows image through Get-Clipboard", System{OS: "windows"}, func(argv []string) (Output, error) {
			switch {
			case argv[4] == "echo ok":
				return said("ok\n")
			case strings.Contains(argv[4], "Get-Clipboard -Format Image"):
				return said("True\r\n")
			}
			return said("False\r\n")
		}, true},
		{"windows text", System{OS: "windows"}, func(argv []string) (Output, error) {
			if argv[4] == "echo ok" {
				return said("ok\n")
			}
			return said("False\r\n")
		}, false},
		{"wsl without powershell.exe and a wayland drawing", System{OS: "linux", WSL: true, Wayland: true}, func(argv []string) (Output, error) {
			if joined(argv) == "wl-paste --list-types" {
				return said("text/plain\nimage/svg+xml\n")
			}
			return missing()
		}, true},
		{"x11 tiff", System{OS: "linux", X11: true}, func(argv []string) (Output, error) {
			if joined(argv) == "xclip -selection clipboard -t TARGETS -o" {
				return said("TARGETS\nimage/tiff\n")
			}
			return missing()
		}, true},
		{"x11 text", System{OS: "linux", X11: true}, func(argv []string) (Output, error) {
			if joined(argv) == "xclip -selection clipboard -t TARGETS -o" {
				return said("TARGETS\nUTF8_STRING\ntext/plain\n")
			}
			return missing()
		}, false},
		{"termux", System{OS: "linux", Termux: true}, func([]string) (Output, error) { return said("image/png\n") }, false},
	}
	for _, c := range cases {
		s := &script{reply: c.reply}
		if got := Has(context.Background(), c.sys, s.run); got != c.want {
			t.Errorf("%s: Has = %v, want %v (ran %v)", c.name, got, c.want, s.runs)
		}
		for _, argv := range s.runs {
			if ran := joined(argv); strings.Contains(ran, "--type") || strings.Contains(ran, "-t image/") ||
				strings.Contains(ran, "ToBase64String") || strings.Contains(ran, "write imgData") {
				t.Errorf("%s: Has extracted the image with %q", c.name, ran)
			}
		}
	}
}

func TestDataURLs(t *testing.T) {
	picture, _ := samples(t)
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture)
	if !DataURL(url+"\n") || DataURL("data:text/plain;base64,aGk=") || DataURL("see "+url) {
		t.Fatal("DataURL classification failed")
	}
	if !DataURL("DATA:IMAGE/PNG;name=shot.png;BASE64,"+base64.StdEncoding.EncodeToString(picture)) || DataURL("data:image/png;base64") ||
		DataURL("data:image/png,raw") || DataURL("data:image/png;base64,iVBO Rw0K") {
		t.Fatal("DataURL classification of parameters, a missing payload, a raw payload or inner white space failed")
	}
}

func TestUsableText(t *testing.T) {
	for text, want := range map[string]bool{"": false, " \n\t": false, string(byteOrderMark): false, "hello": true, "a\x00b": false,
		"\x01\x02\x03\x04": false, "line one\nline two\r\n": true} {
		if got := Usable(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// TestAVIFBecomesPNG converts AVIF bytes to a PNG of the image's size, as Read does for an AVIF clipboard image, and expects AVIF
// files with boxes that make the AVIF reader panic to give an error.
func TestAVIFBecomesPNG(t *testing.T) {
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	img, err := Made(context.Background(), nil, encoded.Bytes())
	if err != nil || !bytes.HasPrefix(img.PNG, signature) || img.Width != 6 || img.Height != 4 {
		t.Fatalf("Made(AVIF) = %dx%d, %v, want a 6x4 PNG", img.Width, img.Height, err)
	}
	for name, data := range map[string][]byte{"empty pitm": imagestest.EmptyPitm(), "wrapped box": imagestest.WrappedBox()} {
		if _, err := Made(context.Background(), nil, data); err == nil {
			t.Errorf("Made(%s AVIF) returned no error", name)
		}
	}
}

func TestKeepAndSweep(t *testing.T) {
	picture, _ := samples(t)
	dir := t.TempDir()
	old := filepath.Join(dir, "clipboard-old.png")
	os.WriteFile(old, picture, 0o600)
	weeks := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(old, weeks, weeks)
	first, err := Keep(dir, Image{PNG: picture})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Keep(dir, Image{PNG: picture})
	if err != nil || first == second || !strings.HasPrefix(filepath.Base(first), "clipboard-") {
		t.Fatalf("%v %s %s", err, first, second)
	}
	if _, err := os.Stat(old); err == nil {
		t.Fatal("stale clipboard image was not pruned")
	}
}

// TestLargeCopiedBMPConvertsToPNGAndOversizedFileIsRefused verifies a 30 MB copied BMP read via osascript furl
// converts to PNG without truncation, while a file over maxSource returns tooLarge with its real size and skips
// ImageMagick completely.
func TestLargeCopiedBMPConvertsToPNGAndOversizedFileIsRefused(t *testing.T) {
	dir := t.TempDir()

	// Valid uncompressed 3200x3200 24-bit BMP (~30.7 MB, > MaxBytes, < maxSource).
	bmpPath := filepath.Join(dir, "large.bmp")
	var buf bytes.Buffer
	if err := bmp.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3200, 3200))); err != nil {
		t.Fatal(err)
	}
	if buf.Len() <= MaxBytes || buf.Len() >= maxSource {
		t.Fatalf("unexpected BMP size %d, want between %d and %d", buf.Len(), MaxBytes, maxSource)
	}
	if err := os.WriteFile(bmpPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &script{reply: func(argv []string) (Output, error) {
		switch {
		case argv[0] == "pngpaste":
			return missing()
		case argv[2] == "clipboard info":
			return said("«class furl», 28")
		case strings.Contains(argv[2], "«class furl»"):
			return said(bmpPath + "\n")
		}
		return failed()
	}}
	img, err := Read(context.Background(), System{OS: "darwin"}, s.run)
	if err != nil {
		t.Fatalf("Read(30 MB BMP) failed: %v", err)
	}
	if !bytes.HasPrefix(img.PNG, signature) || img.Width != 3200 || img.Height != 3200 {
		t.Fatalf("Read(30 MB BMP) = %dx%d PNG=%v, want 3200x3200 PNG", img.Width, img.Height, bytes.HasPrefix(img.PNG, signature))
	}

	// File of maxSource+1 bytes returns tooLarge naming its real size and "64 MB" with no ImageMagick invocation.
	oversizedPath := filepath.Join(dir, "huge.bmp")
	f, err := os.Create(oversizedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxSource + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	overScript := &script{reply: func(argv []string) (Output, error) {
		switch {
		case argv[0] == "pngpaste":
			return missing()
		case argv[2] == "clipboard info":
			return said("«class furl», 28")
		case strings.Contains(argv[2], "«class furl»"):
			return said(oversizedPath + "\n")
		}
		return failed()
	}}
	_, err = Read(context.Background(), System{OS: "darwin"}, overScript.run)
	tl, ok := errors.AsType[tooLarge](err)
	if !ok || tl.size != maxSource+1 {
		t.Fatalf("Read(maxSource+1) err = %v, want tooLarge(%d)", err, maxSource+1)
	}
	if !strings.Contains(err.Error(), "64 MB") || !strings.Contains(err.Error(), "67.1 MB") {
		t.Fatalf("tooLarge error = %q, want real size and 64 MB limit", err.Error())
	}
	for _, argv := range overScript.runs {
		if argv[0] == "magick" || argv[0] == "convert" {
			t.Fatalf("ImageMagick was unexpectedly invoked: %v", argv)
		}
	}
}

// TestWrittenEdgeCases verifies written returns (nil, nil) for missing, empty, and directory paths.
func TestWrittenEdgeCases(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.png")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing":   filepath.Join(dir, "missing.png"),
		"empty":     empty,
		"directory": dir,
	} {
		data, err := written(path)
		if data != nil || err != nil {
			t.Errorf("written(%s) = (%d bytes, %v), want (nil, nil)", name, len(data), err)
		}
	}
}

// TestOversizedPowerShellOfferedMagickAndCapped verifies T117 size-limit propagation across PowerShell, offered
// (wl-paste/xclip), ImageMagick, capped stdout buffering, and unconvertible Made payloads.
func TestOversizedPowerShellOfferedMagickAndCapped(t *testing.T) {
	// PowerShell exit code 3 with TOOLARGE <size> returns tooLarge with that size.
	psTooLarge := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "powershell.exe" && strings.Contains(argv[4], "FileDropList") {
			return Output{Stdout: []byte("TOOLARGE 99999999\r\n"), Code: oversizedCode}, nil
		}
		return failed()
	}}
	_, err := Read(context.Background(), System{OS: "linux", WSL: true}, psTooLarge.run)
	if tl, ok := errors.AsType[tooLarge](err); !ok || tl.size != 99999999 {
		t.Fatalf("PowerShell TOOLARGE = %v, want tooLarge(99999999)", err)
	}

	// PowerShell exit code 3 with unrecognized text is passed over.
	psOther := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "powershell.exe" {
			return Output{Stdout: []byte("something else"), Code: oversizedCode}, nil
		}
		return missing()
	}}
	if _, err := Read(context.Background(), System{OS: "linux", WSL: true}, psOther.run); !errors.Is(err, ErrNone) {
		t.Fatalf("PowerShell code 3 non-TOOLARGE = %v, want ErrNone", err)
	}

	// PowerShell runner hitting capped stdout overflow propagates tooLarge instead of ErrNone.
	psOver := &script{reply: func(argv []string) (Output, error) {
		if argv[0] == "powershell.exe" {
			return Output{}, errOutputOver
		}
		return missing()
	}}
	if _, err := Read(context.Background(), System{OS: "linux", WSL: true}, psOver.run); !errors.As(err, new(tooLarge)) {
		t.Fatalf("PowerShell errOutputOver = %v, want tooLarge", err)
	}

	// offered with stdout over maxSource gives tooLarge.
	bigStdout := make([]byte, maxSource+1)
	wlOver := &script{reply: func(argv []string) (Output, error) {
		switch joined(argv) {
		case "wl-paste --list-types":
			return said("image/png\n")
		case "wl-paste --type image/png":
			return Output{Stdout: bigStdout}, nil
		}
		return missing()
	}}
	if tl, ok := errors.AsType[tooLarge](func() error {
		_, err := Read(context.Background(), System{OS: "linux", Wayland: true}, wlOver.run)
		return err
	}()); !ok || tl.size != maxSource+1 {
		t.Fatalf("offered over maxSource = (%+v, %v), want tooLarge(%d)", tl, ok, maxSource+1)
	}

	// offered when Run overflows capped stdout propagates tooLarge instead of ErrNone.
	wlCap := &script{reply: func(argv []string) (Output, error) {
		switch joined(argv) {
		case "wl-paste --list-types":
			return said("image/png\n")
		case "wl-paste --type image/png":
			return Output{}, errOutputOver
		}
		return missing()
	}}
	if _, err := Read(context.Background(), System{OS: "linux", Wayland: true}, wlCap.run); !errors.As(err, new(tooLarge)) {
		t.Fatalf("offered errOutputOver = %v, want tooLarge", err)
	}

	// ImageMagick output larger than maxSource propagates tooLarge out of magick and Made.
	magickOver := &script{reply: func(argv []string) (Output, error) {
		outPath := strings.TrimPrefix(argv[2], "png:")
		f, err := os.Create(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(maxSource + 5); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		return Output{}, nil
	}}
	_, err = Made(context.Background(), magickOver.run, []byte("unrecognized-format-bytes"))
	if tl, ok := errors.AsType[tooLarge](err); !ok || tl.size != maxSource+5 {
		t.Fatalf("Made(oversized magick output) = %v, want tooLarge(%d)", err, maxSource+5)
	}

	// capped accepts exact base64(maxSource bytes) without overflowing.
	exactB64 := base64.StdEncoding.EncodedLen(maxSource)
	c := &capped{}
	chunk := bytes.Repeat([]byte("A"), 1<<20)
	for rem := exactB64; rem > 0; {
		n := min(rem, len(chunk))
		if _, err := c.Write(chunk[:n]); err != nil {
			t.Fatalf("capped refused exact base64(maxSource) at remaining %d: %v", rem, err)
		}
		rem -= n
	}
	if c.over || c.Len() != exactB64 {
		t.Fatalf("capped state = (len=%d, over=%v), want (len=%d, over=false)", c.Len(), c.over, exactB64)
	}
	if _, err := c.Write(make([]byte, maxOutput-exactB64+1)); !errors.Is(err, errOutputOver) || !c.over {
		t.Fatalf("capped past maxOutput = (%v, over=%v), want errOutputOver and over=true", err, c.over)
	}

	// Made with unconvertible data larger than MaxBytes reports "Cannot convert" without naming a size.
	unconvertible := bytes.Repeat([]byte("Z"), MaxBytes+1)
	_, err = Made(context.Background(), nil, unconvertible)
	if err == nil || !strings.Contains(err.Error(), "Cannot convert") || strings.Contains(err.Error(), "MB") {
		t.Fatalf("Made(unconvertible > MaxBytes) = %v, want Cannot convert without size", err)
	}
}
