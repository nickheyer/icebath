// The image on the clipboard of the computer the app runs on, read with the program each system has for it, as a PNG a message attaches
package clipimage

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Largest image a message takes, and the most pixels it may be, as the labels of the prompt take them
	MaxBytes  = 20 << 20
	MaxPixels = 100_000_000
	// Longest the reading of the clipboard image may take in all
	Limit = 15 * time.Second
	// Most a program reading the clipboard may print, past which what it printed is refused
	maxOutput = 64 << 20
	// Age past which a kept image, or a page rendered from a PDF, is removed as the next one is kept
	KeptFor = 7 * 24 * time.Hour
)

// What the clipboard is read on
type System struct {
	OS string
	// Linux under WSL, whose clipboard is the one of Windows
	WSL bool
	// A Wayland display, an X11 display is named
	Wayland, X11 bool
	// The terminal reaches this computer over SSH, so its clipboard is no clipboard of the user's own computer
	Remote bool
	// This process runs in a container, or in Termux, neither of which holds a desktop clipboard
	Contained, Termux bool
}

// The system this process runs on, as its environment tells it
func Here() System {
	return System{
		OS:        runtime.GOOS,
		WSL:       os.Getenv("WSL_INTEROP") != "" || os.Getenv("WSL_DISTRO_NAME") != "",
		Wayland:   os.Getenv("WAYLAND_DISPLAY") != "",
		X11:       os.Getenv("DISPLAY") != "",
		Remote:    os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "",
		Contained: proc.Contained(),
		Termux:    proc.Termux(),
	}
}

// What a program printed on its output and how it ended
type Output struct {
	Stdout []byte
	Code   int
}

// Runs a program to its end within its limit, with nothing on its input, and gives what it printed. An error for one that could not
// start, ran past its limit or printed too much, exec.ErrNotFound under it for one that is not installed
type Runner func(ctx context.Context, argv []string, limit time.Duration) (Output, error)

// Variables of the desktop a clipboard program reaches it through, beside those of the machine
var desktop = []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WSL_INTEROP", "WSL_DISTRO_NAME",
	"WSLENV"}

// Output of a program past which its writes fail
type capped struct {
	bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > maxOutput {
		c.over = true
		return 0, errors.New("the program's output is over the clipboard image size limit")
	}
	return c.Buffer.Write(p)
}

// Runs a program of this computer as a helper acting for no profile, with the variables of the desktop, never through a shell
func Run(ctx context.Context, argv []string, limit time.Duration) (Output, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := proc.Helper(ctx, desktop, argv...)
	out := &capped{}
	cmd.Stdout = out
	err := cmd.Run()
	switch exit, exited := errors.AsType[*exec.ExitError](err); {
	case out.over:
		return Output{}, fmt.Errorf("the output from %s is over the clipboard image size limit", argv[0])
	case ctx.Err() != nil:
		return Output{}, fmt.Errorf("%s took longer than %s", argv[0], limit)
	case exited:
		return Output{Stdout: out.Bytes(), Code: exit.ExitCode()}, nil
	case err != nil:
		return Output{}, err
	}
	return Output{Stdout: out.Bytes()}, nil
}

// Whether a program is on the search path of this process
func Installed(program string) bool {
	_, err := exec.LookPath(program)
	return err == nil
}

// The image on the clipboard, as a PNG
type Image struct {
	PNG           []byte
	Width, Height int
	// Program that read it, as a user knows it
	From string
}

// The clipboard holds no image
var ErrNone = errors.New("The clipboard has no image.")

// A program reading clipboard images that this computer lacks, with the package of each package manager that installs it
type Missing struct {
	Program, Package string
	Packages         map[string]string
}

func (m *Missing) Error() string {
	return "Pasting an image needs " + m.Program + ", of the package " + m.Package + ", on this desktop."
}

// What installs it here: the command of the package manager of this system, otherwise the package to install
func (m *Missing) Remedy() string {
	if installer, ok := proc.Installs(m.Packages); ok {
		return "Install it with `" + installer.Command() + "`, or paste or drop the image file's path into the prompt."
	}
	return "Install the package " + m.Package + ", or paste or drop the image file's path into the prompt."
}

// No desktop clipboard is reachable from this terminal: why, as the end of a sentence
type Unreachable struct {
	Why string
}

func (u *Unreachable) Error() string {
	return "No desktop clipboard is reachable from this terminal, " + u.Why + " Paste or drop the image file's path into the prompt."
}

// Programs that read clipboard images, each with the package of each package manager that installs it
var (
	wlPaste    = Missing{Program: "wl-paste", Package: "wl-clipboard", Packages: everywhere("wl-clipboard")}
	xclip      = Missing{Program: "xclip", Package: "xclip", Packages: everywhere("xclip")}
	powershell = Missing{Program: "PowerShell", Package: "Microsoft.PowerShell", Packages: map[string]string{"winget": "Microsoft.PowerShell",
		"scoop": "pwsh", "choco": "powershell-core"}}
)

// The same package name with every package manager of Linux
func everywhere(name string) map[string]string {
	out := map[string]string{}
	for _, manager := range []string{"apt-get", "dnf", "yum", "zypper", "pacman", "apk"} {
		out[manager] = name
	}
	return out
}

// What keeps this computer from reading a clipboard image: a *Missing program, an *Unreachable desktop, nil when nothing does. Has says
// whether a program is installed. Under WSL the clipboard of Windows is read through powershell.exe, otherwise through the display WSL
// shows, as Sources tries them
func Blocker(sys System, has func(program string) bool) error {
	switch {
	case sys.OS == "darwin":
		return nil
	case sys.OS == "windows":
		if has("powershell") || has("pwsh") {
			return nil
		}
		return &powershell
	case sys.Termux:
		return &Unreachable{Why: "because the Termux clipboard only supports text."}
	case sys.WSL && has("powershell.exe"):
		return nil
	case sys.Wayland:
		if has("wl-paste") {
			return nil
		}
		return &wlPaste
	case sys.X11:
		if has("xclip") {
			return nil
		}
		return &xclip
	case sys.WSL:
		return &Unreachable{Why: "because this WSL distribution can't start the Windows powershell.exe."}
	case sys.Remote:
		return &Unreachable{Why: "because it reaches this computer over SSH, which has no desktop."}
	case sys.Contained:
		return &Unreachable{Why: "as icebath runs in a container."}
	}
	return &Unreachable{Why: "because this computer has no desktop session."}
}

// Programs that read the clipboard image of the system, tried in this order
func Sources(sys System) []string {
	switch {
	case sys.OS == "darwin":
		return []string{"pngpaste", "osascript"}
	case sys.OS == "windows":
		return []string{"powershell"}
	case sys.Termux:
		return nil
	}
	var sources []string
	if sys.WSL {
		sources = append(sources, "powershell.exe")
	}
	if sys.Wayland {
		sources = append(sources, "wl-paste")
	}
	return append(sources, "xclip")
}

// Read returns the clipboard image as a PNG within the bounds, trying the system's clipboard programs in turn. It returns ErrNone when the
// clipboard has no image, and an error when the image found can't be a PNG within the bounds. When the context ends, the error gives how
// long the reading took
func Read(ctx context.Context, sys System, run Runner) (Image, error) {
	dir, err := os.MkdirTemp("", "icebath-clipboard-")
	if err != nil {
		return Image{}, err
	}
	defer os.RemoveAll(dir)
	for _, source := range Sources(sys) {
		var data []byte
		switch source {
		case "pngpaste":
			data = pngpaste(ctx, run, dir)
		case "osascript":
			data = osascript(ctx, run, dir)
		case "powershell":
			if exe := powershellOf(ctx, run); exe != "" {
				data = fromPowershell(ctx, run, exe, 15*time.Second)
			}
		case "powershell.exe":
			data = fromPowershell(ctx, run, source, 15*time.Second)
		case "wl-paste":
			data = offered(ctx, run, []string{"wl-paste", "--list-types"}, func(mime string) []string { return []string{"wl-paste", "--type", mime} })
		case "xclip":
			data = offered(ctx, run, []string{"xclip", "-selection", "clipboard", "-t", "TARGETS", "-o"},
				func(mime string) []string { return []string{"xclip", "-selection", "clipboard", "-t", mime, "-o"} })
		}
		if ctx.Err() != nil {
			return Image{}, fmt.Errorf("Reading the clipboard image took longer than %d seconds.", int(Limit/time.Second))
		}
		if len(data) > 0 {
			img, err := Made(ctx, run, data)
			img.From = source
			return img, err
		}
	}
	return Image{}, ErrNone
}

// Bytes of a file a program wrote, nil for none or an empty one
func written(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

// The clipboard image pngpaste saves into a file, nil when it is not installed or found none
func pngpaste(ctx context.Context, run Runner, dir string) []byte {
	dest := filepath.Join(dir, "pngpaste.png")
	out, err := run(ctx, []string{"pngpaste", dest}, 3*time.Second)
	if err != nil || out.Code != 0 {
		return nil
	}
	return written(dest)
}

// What an AppleScript expression prints, empty on any failure
func applescript(ctx context.Context, run Runner, expression string, limit time.Duration) string {
	out, err := run(ctx, []string{"osascript", "-e", expression}, limit)
	if err != nil || out.Code != 0 {
		return ""
	}
	return strings.ToValidUTF8(string(out.Stdout), string(utf8.RuneError))
}

// Whether the clipboard info of macOS lists a PNG or a TIFF bitmap
func bitmap(info string) bool {
	return strings.Contains(info, "«class PNGf»") || strings.Contains(info, "«class TIFF»")
}

// Extensions of the files whose copy in Finder or Explorer is taken for a clipboard image
var fileImages = []string{".bmp", ".gif", ".jpeg", ".jpg", ".png", ".tif", ".tiff", ".webp"}

// The clipboard image of macOS: its bitmap written out as a PNG through AppleScript, otherwise the image file Finder copied, nil for none
func osascript(ctx context.Context, run Runner, dir string) []byte {
	info := applescript(ctx, run, "clipboard info", 3*time.Second)
	if !bitmap(info) {
		if !strings.Contains(info, "«class furl»") {
			return nil
		}
		path := strings.TrimSpace(applescript(ctx, run, "POSIX path of (the clipboard as «class furl»)", 3*time.Second))
		if !slices.Contains(fileImages, strings.ToLower(filepath.Ext(path))) {
			return nil
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return nil
		}
		return written(path)
	}
	dest := filepath.Join(dir, "osascript.png")
	script := "try\n" +
		"  set imgData to the clipboard as «class PNGf»\n" +
		"  set f to open for access POSIX file \"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(dest) + "\" with write permission\n" +
		"  write imgData to f\n" +
		"  close access f\n" +
		"on error\n" +
		"  return \"fail\"\n" +
		"end try\n"
	out, err := run(ctx, []string{"osascript", "-e", script}, 5*time.Second)
	if err != nil || out.Code != 0 || strings.Contains(string(out.Stdout), "fail") {
		return nil
	}
	return written(dest)
}

// Flags every PowerShell script runs with
var powershellFlags = []string{"-NoProfile", "-NonInteractive"}

// First PowerShell of Windows that answers, empty when neither does
func powershellOf(ctx context.Context, run Runner) string {
	for _, exe := range []string{"powershell", "pwsh"} {
		out, err := run(ctx, append(append([]string{exe}, powershellFlags...), "-Command", "echo ok"), 5*time.Second)
		if err == nil && out.Code == 0 && strings.Contains(string(out.Stdout), "ok") {
			return exe
		}
	}
	return ""
}

// Scripts that print the clipboard image of Windows as base64 PNG, tried in order: the bitmap through Windows Forms, the image Get-Clipboard
// gives as a GDI image or a WPF bitmap, then the first image file of the files Explorer copied
func powershellScripts() []string {
	quoted := make([]string, len(fileImages))
	for i, ext := range fileImages {
		quoted[i] = "'" + ext + "'"
	}
	return []string{
		"Add-Type -AssemblyName System.Windows.Forms;" +
			"Add-Type -AssemblyName System.Drawing;" +
			"$img = [System.Windows.Forms.Clipboard]::GetImage();" +
			"if ($null -eq $img) { exit 1 }" +
			"$ms = New-Object System.IO.MemoryStream;" +
			"$img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png);" +
			"[System.Convert]::ToBase64String($ms.ToArray())",
		"try { " +
			"Add-Type -AssemblyName System.Drawing;" +
			"Add-Type -AssemblyName PresentationCore;" +
			"Add-Type -AssemblyName WindowsBase;" +
			"$img = Get-Clipboard -Format Image -ErrorAction Stop;" +
			"if ($null -eq $img) { exit 1 }" +
			"$ms = New-Object System.IO.MemoryStream;" +
			"if ($img -is [System.Drawing.Image]) {" +
			"$img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png)" +
			"} elseif ($img -is [System.Windows.Media.Imaging.BitmapSource]) {" +
			"$enc = New-Object System.Windows.Media.Imaging.PngBitmapEncoder;" +
			"$enc.Frames.Add([System.Windows.Media.Imaging.BitmapFrame]::Create($img));" +
			"$enc.Save($ms)" +
			"} else { exit 2 }" +
			"[System.Convert]::ToBase64String($ms.ToArray())" +
			"} catch { exit 1 }",
		"try { " +
			"$files = Get-Clipboard -Format FileDropList -ErrorAction Stop;" +
			"$exts = @(" + strings.Join(quoted, ",") + ");" +
			"$hit = $files | Where-Object { $exts -contains ([System.IO.Path]::GetExtension($_).ToLowerInvariant()) } | Select-Object -First 1;" +
			"if ($null -eq $hit) { exit 1 }" +
			"[System.Convert]::ToBase64String([System.IO.File]::ReadAllBytes($hit))" +
			"} catch { exit 1 }",
	}
}

// The clipboard image of Windows through a PowerShell, the first script that prints one, nil when none does or the program is missing
func fromPowershell(ctx context.Context, run Runner, exe string, limit time.Duration) []byte {
	for _, script := range powershellScripts() {
		out, err := run(ctx, append(append([]string{exe}, powershellFlags...), "-Command", script), limit)
		switch {
		case err != nil && errors.Is(err, exec.ErrNotFound):
			return nil
		case err != nil || out.Code != 0:
			continue
		}
		text := strings.TrimSpace(string(out.Stdout))
		if text == "" {
			continue
		}
		data, err := base64.StdEncoding.Strict().DecodeString(text)
		if err == nil && len(data) > 0 {
			return data
		}
	}
	return nil
}

// Types of image a clipboard offers, the one taken first first
var preferred = []string{"image/png", "image/jpeg", "image/bmp", "image/gif", "image/webp"}

// The type of image to take among the lines a clipboard program listed, empty for none
func Preferred(listed string) string {
	types := strings.Fields(listed)
	for _, mime := range preferred {
		if slices.Contains(types, mime) {
			return mime
		}
	}
	return ""
}

// The clipboard image of a display, of the type taken first among those the list program says the clipboard offers, read by the program
// get gives for it. nil when it offers no image or a program is missing
func offered(ctx context.Context, run Runner, list []string, get func(mime string) []string) []byte {
	out, err := run(ctx, list, 3*time.Second)
	if err != nil || out.Code != 0 {
		return nil
	}
	mime := Preferred(string(out.Stdout))
	if mime == "" {
		return nil
	}
	read, err := run(ctx, get(mime), 5*time.Second)
	if err != nil || read.Code != 0 {
		return nil
	}
	return read.Stdout
}

// Leading bytes of a PNG file
var signature = []byte("\x89PNG\r\n\x1a\n")

// The image as a PNG within the bounds: a PNG as it is, any other format the decoders read made PNG, otherwise made PNG by ImageMagick
// where a runner is given. Refused in words when nothing reads it or it is too large, one of too many pixels before it is decoded
func Made(ctx context.Context, run Runner, data []byte) (Image, error) {
	if !bytes.HasPrefix(data, signature) {
		if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && config.Width*config.Height > MaxPixels {
			return Image{}, tooManyPixels(config)
		}
		made, err := toPNG(data)
		if err != nil && run != nil {
			made, err = magick(ctx, run, data)
		}
		if err != nil {
			return Image{}, errors.New("The clipboard image is in a format that icebath can't convert to PNG.")
		}
		data = made
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	switch {
	case err != nil:
		return Image{}, errors.New("The clipboard image could not be read.")
	case len(data) > MaxBytes:
		return Image{}, fmt.Errorf("The clipboard image is %s, over the %s image limit.", strs.Size(float64(len(data))),
			strs.Size(MaxBytes))
	case config.Width*config.Height > MaxPixels:
		return Image{}, tooManyPixels(config)
	}
	return Image{PNG: data, Width: config.Width, Height: config.Height}, nil
}

// Refusal of an image of more pixels than an image may be
func tooManyPixels(config image.Config) error {
	return fmt.Errorf("The clipboard image is %d by %d pixels, over the image size limit.", config.Width, config.Height)
}

// The image in the bytes made a PNG by the decoders of icebath
func toPNG(data []byte) ([]byte, error) {
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, decoded); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// The image in the bytes made a PNG by ImageMagick, magick where it is version 7 and convert before that
func magick(ctx context.Context, run Runner, data []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "icebath-clipboard-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "clipboard"), filepath.Join(dir, "clipboard.png")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	for _, argv := range [][]string{{"magick", in, "png:" + out}, {"convert", in, "png:" + out}} {
		if result, err := run(ctx, argv, 10*time.Second); err == nil && result.Code == 0 {
			if made := written(out); bytes.HasPrefix(made, signature) {
				return made, nil
			}
		}
	}
	return nil, errors.New("ImageMagick could not convert it to PNG")
}

// Whether the text is an image as a data URL, as a terminal or a browser pastes one: data:image/<type>;base64,<data>
func DataURL(text string) bool {
	text = strings.TrimSpace(text)
	head, _, found := strings.Cut(text, ",")
	return found && strings.HasPrefix(strings.ToLower(head), "data:image/") && strings.HasSuffix(strings.ToLower(head), ";base64") &&
		!strings.ContainsAny(text, " \t\r\n")
}

// The image of a data URL as a PNG within the bounds
func FromDataURL(text string) (Image, error) {
	_, payload, _ := strings.Cut(strings.TrimSpace(text), ",")
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(payload); err != nil {
			return Image{}, errors.New("The pasted image could not be read.")
		}
	}
	img, err := Made(context.Background(), nil, data)
	img.From = "the terminal"
	return img, err
}

// Mark some programs put at the start of text, which is no text of its own
const byteOrderMark = rune(0xFEFF)

// Whether text read from the clipboard is text a person meant: not empty or space alone, no NUL, and at most a few control or replacement
// characters among them, unlike what an image read as text leaves
func Usable(text string) bool {
	if strings.TrimSpace(strings.ReplaceAll(text, string(byteOrderMark), "")) == "" || strings.ContainsRune(text, 0) {
		return false
	}
	suspicious, units := 0, 0
	for _, r := range text {
		units += max(1, utf16.RuneLen(r))
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' || r == utf8.RuneError {
			suspicious++
		}
	}
	return suspicious <= max(2, units*2/100)
}

// Writes the image into the folder as a file of its own, named for when it was pasted, the files kept there longer than a week removed
// first. The path of the file
func Keep(dir string, img Image) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	fsx.Sweep(dir, KeptFor)
	stamp := "clipboard-" + time.Now().Format("20060102-150405")
	for n := 1; ; n++ {
		name := stamp + ".png"
		if n > 1 {
			name = stamp + "-" + strconv.Itoa(n) + ".png"
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(img.PNG)
		if closed := f.Close(); err == nil {
			err = closed
		}
		if err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
}
