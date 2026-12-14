// Package clipimage reads images from the system clipboard and converts them to PNG for prompt attachments.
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
	"io"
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
	// MaxBytes and MaxPixels bound decoded clipboard image size.
	MaxBytes  = 20 << 20
	MaxPixels = 100_000_000
	// Limit is the maximum duration for reading a clipboard image.
	Limit = 15 * time.Second
	// maxOutput caps stdout read from clipboard helper commands.
	maxOutput = 64 << 20
	// KeptFor is the retention window before saved clipboard images are pruned.
	KeptFor = 7 * 24 * time.Hour
)

// System describes the host OS and display environment.
type System struct {
	OS string
	// Linux under WSL, which delegates to the Windows clipboard.
	WSL bool
	// Active Wayland or X11 display servers.
	Wayland, X11 bool
	// True when running inside an SSH session.
	Remote bool
	// True when running in a container or Termux without a desktop clipboard.
	Contained, Termux bool
}

// Here detects the current System from process environment variables.
func Here() System {
	return System{
		OS:        runtime.GOOS,
		WSL:       underWSL(),
		Wayland:   os.Getenv("WAYLAND_DISPLAY") != "",
		X11:       os.Getenv("DISPLAY") != "",
		Remote:    Remote(os.Getenv),
		Contained: proc.Contained(),
		Termux:    proc.Termux(),
	}
}

// underWSL reports whether this process runs under the Windows Subsystem for Linux.
func underWSL() bool {
	return os.Getenv("WSL_INTEROP") != "" || os.Getenv("WSL_DISTRO_NAME") != ""
}

// Remote reports whether getenv describes an SSH session, where the clipboard tools of this machine reach the remote host's
// clipboard rather than the one in front of the person.
func Remote(getenv func(string) string) bool {
	return getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" || getenv("SSH_CLIENT") != ""
}

// Output stores stdout and exit code from a clipboard helper command.
type Output struct {
	Stdout []byte
	Code   int
}

// Runner executes argv with a timeout and returns its stdout and exit code.
type Runner func(ctx context.Context, argv []string, limit time.Duration) (Output, error)

// desktop lists environment variables forwarded to clipboard helper commands.
var desktop = []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WSL_INTEROP", "WSL_DISTRO_NAME",
	"WSLENV"}

// capped buffers stdout up to maxOutput bytes.
type capped struct {
	bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > maxOutput {
		c.over = true
		return 0, errors.New("clipboard command output exceeds size limit")
	}
	return c.Buffer.Write(p)
}

// Run executes argv as a clean helper process with desktop environment variables. The program is looked up with Find, so only a
// copy in a PATH folder nobody else can change ever runs.
func Run(ctx context.Context, argv []string, limit time.Duration) (Output, error) {
	program, err := Find(argv[0])
	if err != nil {
		return Output{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := proc.Helper(ctx, desktop, append([]string{program}, argv[1:]...)...)
	out := &capped{}
	cmd.Stdout = out
	err = cmd.Run()
	switch exit, exited := errors.AsType[*exec.ExitError](err); {
	case out.over:
		return Output{}, fmt.Errorf("%s output exceeds clipboard image size limit", argv[0])
	case ctx.Err() != nil:
		return Output{}, fmt.Errorf("%s timed out after %s", argv[0], limit)
	case exited:
		return Output{Stdout: out.Bytes(), Code: exit.ExitCode()}, nil
	case err != nil:
		return Output{}, err
	}
	return Output{Stdout: out.Bytes()}, nil
}

// Installed reports whether program is available in a PATH folder Find trusts.
func Installed(program string) bool {
	_, err := Find(program)
	return err == nil
}

// Image stores a PNG-encoded clipboard image and its dimensions.
type Image struct {
	PNG           []byte
	Width, Height int
	// Name of the tool or source that produced the image.
	From string
}

// ErrNone indicates the clipboard does not contain an image.
var ErrNone = errors.New("No image found on the clipboard.")

// Missing describes a required clipboard helper tool that is not installed.
type Missing struct {
	Program, Package string
	Packages         map[string]string
}

func (m *Missing) Error() string {
	return "Pasting images requires " + m.Program + " (package: " + m.Package + ")."
}

// Remedy returns an installation command or fallback instructions.
func (m *Missing) Remedy() string {
	if installer, ok := proc.Installs(m.Packages); ok {
		return "Install it with `" + installer.Command() + "`, or paste or drop the image file's path into the prompt."
	}
	return "Install the package " + m.Package + ", or paste or drop the image file's path into the prompt."
}

// Unreachable indicates no desktop clipboard is accessible from this environment.
type Unreachable struct {
	Why string
}

func (u *Unreachable) Error() string {
	return u.Why + " Paste or drop the image path into the prompt instead."
}

// Missing-tool definitions with Linux and Windows package mappings.
var (
	wlPaste    = Missing{Program: "wl-paste", Package: "wl-clipboard", Packages: everywhere("wl-clipboard")}
	xclip      = Missing{Program: "xclip", Package: "xclip", Packages: everywhere("xclip")}
	powershell = Missing{Program: "PowerShell", Package: "Microsoft.PowerShell", Packages: map[string]string{"winget": "Microsoft.PowerShell",
		"scoop": "pwsh", "choco": "powershell-core"}}
)

// everywhere maps a single package name across common Linux package managers.
func everywhere(name string) map[string]string {
	out := map[string]string{}
	for _, manager := range []string{"apt-get", "dnf", "yum", "zypper", "pacman", "apk"} {
		out[manager] = name
	}
	return out
}

// Blocker returns a *Missing or *Unreachable error explaining why clipboard images cannot be read on sys, or nil if ready.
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
		return &Unreachable{Why: "Termux only supports clipboard text."}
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
		return &Unreachable{Why: "WSL cannot start powershell.exe to read the Windows clipboard."}
	case sys.Remote:
		return &Unreachable{Why: "This SSH session cannot read the desktop clipboard."}
	case sys.Contained:
		return &Unreachable{Why: "This container cannot read the desktop clipboard."}
	}
	return &Unreachable{Why: "No desktop session is available."}
}

// Sources returns the ordered list of clipboard backends to try for sys.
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

// Read extracts a clipboard image as a PNG within MaxBytes and MaxPixels, returning ErrNone if no image is present.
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
			return Image{}, fmt.Errorf("Reading the clipboard image timed out after %d seconds.", int(Limit/time.Second))
		}
		if len(data) > 0 {
			img, err := Made(ctx, run, data)
			img.From = source
			return img, err
		}
	}
	return Image{}, ErrNone
}

// ErrUnread reports a clipboard that holds an image no source could extract.
var ErrUnread = errors.New("The clipboard holds an image, but it could not be read. Copy the image again or save it to a file and attach the file.")

// Has reports quickly whether the clipboard holds an image, or a copied image file, without extracting it. It asks the same sources
// Read uses, in the same order.
func Has(ctx context.Context, sys System, run Runner) bool {
	for _, source := range Sources(sys) {
		switch source {
		case "osascript":
			info := applescript(ctx, run, "clipboard info", 3*time.Second)
			if bitmap(info) || strings.Contains(info, "«class furl»") && copiedImage(ctx, run) != "" {
				return true
			}
		case "powershell":
			if exe := powershellOf(ctx, run); exe != "" && powershellHas(ctx, run, exe, 5*time.Second) {
				return true
			}
		case "powershell.exe":
			if powershellHas(ctx, run, source, 8*time.Second) {
				return true
			}
		case "wl-paste":
			if out, err := run(ctx, []string{"wl-paste", "--list-types"}, 3*time.Second); err == nil && out.Code == 0 &&
				slices.ContainsFunc(strings.Fields(string(out.Stdout)), func(mime string) bool { return strings.HasPrefix(mime, "image/") }) {
				return true
			}
		case "xclip":
			if out, err := run(ctx, []string{"xclip", "-selection", "clipboard", "-t", "TARGETS", "-o"}, 3*time.Second); err == nil &&
				out.Code == 0 && Preferred(string(out.Stdout)) != "" {
				return true
			}
		}
		if ctx.Err() != nil {
			return false
		}
	}
	return false
}

// copiedImage returns the path of an image file copied in Finder, or "" when the clipboard does not name one.
func copiedImage(ctx context.Context, run Runner) string {
	path := strings.TrimSpace(applescript(ctx, run, "POSIX path of (the clipboard as «class furl»)", 3*time.Second))
	if !slices.Contains(fileImages, strings.ToLower(filepath.Ext(path))) {
		return ""
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

// powershellChecks are the PowerShell probes matching powershellScripts: a bitmap through Windows Forms, an image through
// Get-Clipboard, and a copied image file. Each prints True when it finds one.
func powershellChecks() []string {
	quoted := make([]string, len(fileImages))
	for i, ext := range fileImages {
		quoted[i] = "'" + ext + "'"
	}
	return []string{
		"Add-Type -AssemblyName System.Windows.Forms;[System.Windows.Forms.Clipboard]::ContainsImage()",
		"try { $img = Get-Clipboard -Format Image -ErrorAction Stop; if ($null -ne $img) { 'True' } else { 'False' } } catch { 'False' }",
		"try { $files = Get-Clipboard -Format FileDropList -ErrorAction Stop;" +
			"$exts = @(" + strings.Join(quoted, ",") + ");" +
			"$hit = $files | Where-Object { $exts -contains ([System.IO.Path]::GetExtension($_).ToLowerInvariant()) } | Select-Object -First 1;" +
			"if ($null -ne $hit) { 'True' } else { 'False' } } catch { 'False' }",
	}
}

// powershellHas runs the PowerShell probes in order and reports whether one found an image. A missing executable ends the chain.
func powershellHas(ctx context.Context, run Runner, exe string, limit time.Duration) bool {
	for _, check := range powershellChecks() {
		out, err := run(ctx, append(append([]string{exe}, powershellFlags...), "-Command", check), limit)
		switch {
		case err != nil && errors.Is(err, exec.ErrNotFound):
			return false
		case err == nil && out.Code == 0 && strings.Contains(string(out.Stdout), "True"):
			return true
		}
	}
	return false
}

// written reads up to MaxBytes+1 bytes from path if it is a non-empty regular file.
func written(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

// pngpaste extracts a clipboard image on macOS using pngpaste.
func pngpaste(ctx context.Context, run Runner, dir string) []byte {
	dest := filepath.Join(dir, "pngpaste.png")
	out, err := run(ctx, []string{"pngpaste", dest}, 3*time.Second)
	if err != nil || out.Code != 0 {
		return nil
	}
	return written(dest)
}

// applescript evaluates an AppleScript expression and returns its UTF-8 stdout.
func applescript(ctx context.Context, run Runner, expression string, limit time.Duration) string {
	out, err := run(ctx, []string{"osascript", "-e", expression}, limit)
	if err != nil || out.Code != 0 {
		return ""
	}
	return strings.ToValidUTF8(string(out.Stdout), string(utf8.RuneError))
}

// bitmap reports whether clipboard info includes a PNG or TIFF payload.
func bitmap(info string) bool {
	return strings.Contains(info, "«class PNGf»") || strings.Contains(info, "«class TIFF»")
}

// fileImages lists image extensions accepted from Finder or Explorer file drops.
var fileImages = []string{".bmp", ".gif", ".jpeg", ".jpg", ".png", ".tif", ".tiff", ".webp"}

// osascript extracts a macOS clipboard bitmap or copied image file via AppleScript.
func osascript(ctx context.Context, run Runner, dir string) []byte {
	info := applescript(ctx, run, "clipboard info", 3*time.Second)
	if !bitmap(info) {
		if !strings.Contains(info, "«class furl»") {
			return nil
		}
		path := copiedImage(ctx, run)
		if path == "" {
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

// powershellFlags disables profile loading and interactive prompts.
var powershellFlags = []string{"-NoProfile", "-NonInteractive"}

// powershellOf returns the first working PowerShell executable ("powershell" or "pwsh").
func powershellOf(ctx context.Context, run Runner) string {
	for _, exe := range []string{"powershell", "pwsh"} {
		out, err := run(ctx, append(append([]string{exe}, powershellFlags...), "-Command", "echo ok"), 5*time.Second)
		if err == nil && out.Code == 0 && strings.Contains(string(out.Stdout), "ok") {
			return exe
		}
	}
	return ""
}

// powershellScripts returns PowerShell snippets to read clipboard bitmaps or copied image files as base64 PNG.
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
			"$info = Get-Item -LiteralPath $hit -ErrorAction Stop;" +
			"if ($info.Length -gt " + strconv.Itoa(MaxBytes+1) + ") {" +
			"$buf = New-Object byte[] " + strconv.Itoa(MaxBytes+1) + ";" +
			"$fs = [System.IO.File]::OpenRead($hit);" +
			"try { [void]$fs.Read($buf, 0, $buf.Length) } finally { $fs.Dispose() };" +
			"[System.Convert]::ToBase64String($buf)" +
			"} else {" +
			"[System.Convert]::ToBase64String([System.IO.File]::ReadAllBytes($hit))" +
			"}" +
			"} catch { exit 1 }",
	}
}

// fromPowershell runs PowerShell clipboard scripts in order and returns the first decoded image.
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

// preferred lists clipboard MIME types in selection priority order.
var preferred = []string{"image/png", "image/jpeg", "image/bmp", "image/gif", "image/webp"}

// Preferred selects the highest-priority image MIME type from a newline- or space-separated list.
func Preferred(listed string) string {
	types := strings.Fields(listed)
	for _, mime := range preferred {
		if slices.Contains(types, mime) {
			return mime
		}
	}
	return ""
}

// offered queries supported clipboard targets via list and fetches the highest-priority image with get.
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

// signature is the PNG magic header.
var signature = []byte("\x89PNG\r\n\x1a\n")

// Made normalizes raw image bytes to a bounded PNG, falling back to ImageMagick when run is non-nil.
func Made(ctx context.Context, run Runner, data []byte) (Image, error) {
	if !bytes.HasPrefix(data, signature) {
		if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && int64(config.Width)*int64(config.Height) > MaxPixels {
			return Image{}, tooManyPixels(config)
		}
		made, err := toPNG(data)
		if err != nil && run != nil {
			made, err = magick(ctx, run, data)
		}
		if err != nil {
			if len(data) > MaxBytes {
				return Image{}, fmt.Errorf("The clipboard image is %s, over the %s image limit.", strs.Size(float64(len(data))),
					strs.Size(MaxBytes))
			}
			return Image{}, errors.New("Cannot convert this clipboard image format to PNG.")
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
	case int64(config.Width)*int64(config.Height) > MaxPixels:
		return Image{}, tooManyPixels(config)
	}
	return Image{PNG: data, Width: config.Width, Height: config.Height}, nil
}

// tooManyPixels returns an error when image dimensions exceed MaxPixels.
func tooManyPixels(config image.Config) error {
	return fmt.Errorf("The clipboard image is %d by %d pixels, over the image size limit.", config.Width, config.Height)
}

// toPNG decodes an image using registered Go decoders and re-encodes it as PNG.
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

// magick converts data to PNG via ImageMagick: "magick", or the "convert" of older releases except on windows, where convert.exe is
// the system's disk format converter.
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
	tries := [][]string{{"magick", in, "png:" + out}}
	if runtime.GOOS != "windows" {
		tries = append(tries, []string{"convert", in, "png:" + out})
	}
	for _, argv := range tries {
		if result, err := run(ctx, argv, 10*time.Second); err == nil && result.Code == 0 {
			if made := written(out); bytes.HasPrefix(made, signature) {
				return made, nil
			}
		}
	}
	return nil, errors.New("ImageMagick could not convert image to PNG")
}

// DataURL reports whether text is a base64-encoded image data URL.
func DataURL(text string) bool {
	text = strings.TrimSpace(text)
	head, _, found := strings.Cut(text, ",")
	return found && strings.HasPrefix(strings.ToLower(head), "data:image/") && strings.HasSuffix(strings.ToLower(head), ";base64") &&
		!strings.ContainsAny(text, " \t\r\n")
}

// FromDataURL decodes a base64 image data URL into a bounded PNG Image.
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

// byteOrderMark is the UTF-8 BOM stripped when checking for blank clipboard text.
const byteOrderMark = rune(0xFEFF)

// Usable reports whether clipboard text is non-blank and free of NULs or excessive control characters.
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

// Keep writes img to a timestamped PNG file in dir after pruning files older than KeptFor.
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
