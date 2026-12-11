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

	"golang.org/x/image/bmp"
)

// pictures returns a small test PNG and matching BMP.
func pictures(t *testing.T) ([]byte, []byte) {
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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
		"text/plain\ntext/html\n": "", "image/bmp\nimage/png\ntext/plain\n": "image/png"} {
		if got := Preferred(listed); got != want {
			t.Errorf("%q: %q, want %q", listed, got, want)
		}
	}
	_, picture := pictures(t)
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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
	picture, _ := pictures(t)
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

func TestDataURLs(t *testing.T) {
	picture, _ := pictures(t)
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture)
	if !DataURL(url+"\n") || DataURL("data:text/plain;base64,aGk=") || DataURL("see "+url) {
		t.Fatal("DataURL classification failed")
	}
	if img, err := FromDataURL(url); err != nil || !bytes.Equal(img.PNG, picture) {
		t.Fatalf("%v", err)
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

func TestKeepAndSweep(t *testing.T) {
	picture, _ := pictures(t)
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
