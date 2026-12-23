// Package clipimage reads images from the clipboard of the computer it runs on and converts them to PNG for attachments.
//
// The server reads its own computer's clipboard with it when AgentService.Attach asks for the clipboard. A client program reads the
// clipboard of the computer the person sits at with the same calls (Blocker, Read, Has) and sends what it reads as
// AttachRequest.data, and it tells pasted text from an image that arrived as text with Usable and DataURL: a data URL goes to the
// server as AttachRequest.data_url, which the server decodes itself.
package clipimage

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/pictures"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// MaxBytes and MaxPixels bound decoded clipboard image size.
	MaxBytes  = 20 << 20
	MaxPixels = 100_000_000
	// readLimit is the longest Read takes to read a clipboard image.
	readLimit = 15 * time.Second
	// hasLimit is the longest Has takes to look for an image on the clipboard.
	hasLimit = 10 * time.Second
	// maxSource caps raw clipboard image bytes before PNG conversion because uncompressed or alternate formats
	// (BMP, TIFF, JPEG, WebP) can be larger than the resulting PNG bounded by MaxBytes. Larger sources are
	// rejected with their actual size (tooLarge) rather than truncated.
	maxSource = 64 << 20
	// maxOutput caps stdout read from clipboard helper commands: the largest source in the base64 form PowerShell sends it in.
	maxOutput = (maxSource+2)/3*4 + 4096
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

// errOutputOver indicates a clipboard helper's stdout exceeded maxOutput.
var errOutputOver = errors.New("clipboard command output exceeds size limit")

// capped buffers stdout up to maxOutput bytes.
type capped struct {
	bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > maxOutput {
		c.over = true
		return 0, errOutputOver
	}
	return c.Buffer.Write(p)
}

// Run executes argv as a clean helper process with desktop environment variables.
// Only executables located in trusted PATH directories (Find) are run.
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
		return Output{}, fmt.Errorf("%s output exceeds clipboard image size limit: %w", argv[0], errOutputOver)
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

// Missing-tool definitions with Linux and Windows package mappings, built on first use.
var (
	wlPaste = sync.OnceValue(func() *Missing {
		return &Missing{Program: "wl-paste", Package: "wl-clipboard", Packages: everywhere("wl-clipboard")}
	})
	xclip      = sync.OnceValue(func() *Missing { return &Missing{Program: "xclip", Package: "xclip", Packages: everywhere("xclip")} })
	powershell = sync.OnceValue(func() *Missing {
		return &Missing{Program: "PowerShell", Package: "Microsoft.PowerShell", Packages: map[string]string{"winget": "Microsoft.PowerShell",
			"scoop": "pwsh", "choco": "powershell-core"}}
	})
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
		return powershell()
	case sys.Termux:
		return &Unreachable{Why: "Termux only supports clipboard text."}
	case sys.WSL && has("powershell.exe"):
		return nil
	case sys.Wayland:
		if has("wl-paste") {
			return nil
		}
		return wlPaste()
	case sys.X11:
		if has("xclip") {
			return nil
		}
		return xclip()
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

// Read extracts a clipboard image as a PNG within MaxBytes and MaxPixels, returning ErrNone if no image is present. It takes at most
// 15 seconds.
func Read(ctx context.Context, sys System, run Runner) (Image, error) {
	asked := ctx
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	dir, err := os.MkdirTemp("", "icebath-clipboard-")
	if err != nil {
		return Image{}, err
	}
	defer os.RemoveAll(dir)
	for _, source := range Sources(sys) {
		var data []byte
		var refused error
		switch source {
		case "pngpaste":
			data, refused = pngpaste(ctx, run, dir)
		case "osascript":
			data, refused = osascript(ctx, run, dir)
		case "powershell":
			if exe := powershellOf(ctx, run); exe != "" {
				data, refused = fromPowershell(ctx, run, exe, 15*time.Second)
			}
		case "powershell.exe":
			data, refused = fromPowershell(ctx, run, source, 15*time.Second)
		case "wl-paste":
			data, refused = offered(ctx, run, []string{"wl-paste", "--list-types"},
				func(mime string) []string { return []string{"wl-paste", "--type", mime} })
		case "xclip":
			data, refused = offered(ctx, run, []string{"xclip", "-selection", "clipboard", "-t", "TARGETS", "-o"},
				func(mime string) []string { return []string{"xclip", "-selection", "clipboard", "-t", mime, "-o"} })
		}
		if ctx.Err() != nil {
			if err := asked.Err(); err != nil {
				return Image{}, err
			}
			return Image{}, fmt.Errorf("Reading the clipboard image timed out after %d seconds.", int(readLimit/time.Second))
		}
		// Stop probing other clipboard sources once one rejects an oversized image so the user sees its size error directly.
		if refused != nil {
			return Image{From: source}, refused
		}
		if len(data) > 0 {
			img, err := Made(ctx, run, data)
			img.From = source
			return img, err
		}
	}
	return Image{}, ErrNone
}

// ErrUnread reports a clipboard that holds an image no source could extract. A client program returns it when Read found no image
// and Has found one.
var ErrUnread = errors.New("The clipboard holds an image, but it could not be read. Copy the image again or save it to a file and attach the file.")

// Has reports quickly whether the clipboard holds an image, or a copied image file, without extracting it. It asks the same sources
// Read uses, in the same order, takes at most 10 seconds, and counts an image of any type, so after Read found none it tells an
// image Read could not extract (ErrUnread) from a clipboard without one (ErrNone).
func Has(ctx context.Context, sys System, run Runner) bool {
	ctx, cancel := context.WithTimeout(ctx, hasLimit)
	defer cancel()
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
				typed(string(out.Stdout)) {
				return true
			}
		case "xclip":
			if out, err := run(ctx, []string{"xclip", "-selection", "clipboard", "-t", "TARGETS", "-o"}, 3*time.Second); err == nil &&
				out.Code == 0 && typed(string(out.Stdout)) {
				return true
			}
		}
		if ctx.Err() != nil {
			return false
		}
	}
	return false
}

// typed reports whether a newline- or space-separated list of clipboard types names an image of any type.
func typed(listed string) bool {
	return slices.ContainsFunc(strings.Fields(listed), func(mime string) bool { return strings.HasPrefix(mime, "image/") })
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

// tooLarge reports that a clipboard image source exceeded maxSource. When size > 0, it carries the actual byte size.
type tooLarge struct {
	size int64
}

func (e tooLarge) Error() string {
	if e.size <= 0 {
		return fmt.Sprintf("The clipboard image is over the %s limit for images icebath converts.", strs.Size(maxSource))
	}
	return fmt.Sprintf("The clipboard image file is %s, over the %s limit for images icebath converts.", strs.Size(float64(e.size)),
		strs.Size(maxSource))
}

// written reads the file at path when it is a regular file that holds something, whole or not at all: a file larger than maxSource
// is refused as tooLarge with its real size, since part of an image decodes to nothing or, worse, to a damaged picture. A file that
// is missing, empty or unreadable gives nothing and no error.
func written(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	info, err := f.Stat()
	switch {
	case err != nil || !info.Mode().IsRegular():
		return nil, nil
	case info.Size() > maxSource:
		return nil, tooLarge{info.Size()}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSource+1))
	switch {
	case err != nil || len(data) == 0:
		return nil, nil
	case len(data) > maxSource:
		// The file grew while it was read.
		return nil, tooLarge{int64(len(data))}
	}
	return data, nil
}

// pngpaste extracts a clipboard image on macOS using pngpaste.
func pngpaste(ctx context.Context, run Runner, dir string) ([]byte, error) {
	dest := filepath.Join(dir, "pngpaste.png")
	out, err := run(ctx, []string{"pngpaste", dest}, 3*time.Second)
	if err != nil || out.Code != 0 {
		return nil, nil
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

// fileImages lists image extensions accepted from Finder or Explorer file drops: every format the server's attach path takes.
var fileImages = []string{".avif", ".bmp", ".gif", ".heic", ".heif", ".ico", ".jpeg", ".jpg", ".png", ".tif", ".tiff", ".webp"}

// osascript extracts a macOS clipboard bitmap or copied image file via AppleScript.
func osascript(ctx context.Context, run Runner, dir string) ([]byte, error) {
	info := applescript(ctx, run, "clipboard info", 3*time.Second)
	if !bitmap(info) {
		if !strings.Contains(info, "«class furl»") {
			return nil, nil
		}
		path := copiedImage(ctx, run)
		if path == "" {
			return nil, nil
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
		return nil, nil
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
			// Report oversized files via a dedicated exit code and byte length instead of streaming partial bytes.
			"if ($info.Length -gt " + strconv.Itoa(maxSource) + ") { '" + oversized + " ' + $info.Length; exit " + strconv.Itoa(oversizedCode) +
			" }" +
			"[System.Convert]::ToBase64String([System.IO.File]::ReadAllBytes($hit))" +
			"} catch { exit 1 }",
	}
}

// oversized is the word a PowerShell script writes before the size of a copied image file larger than maxSource, and oversizedCode
// the code it then exits with.
const (
	oversized     = "TOOLARGE"
	oversizedCode = 3
)

// fromPowershell runs PowerShell clipboard scripts in order and returns the first decoded image, or tooLarge for a copied image
// file or helper output exceeding maxSource.
func fromPowershell(ctx context.Context, run Runner, exe string, limit time.Duration) ([]byte, error) {
	for _, script := range powershellScripts() {
		out, err := run(ctx, append(append([]string{exe}, powershellFlags...), "-Command", script), limit)
		switch {
		case err != nil && errors.Is(err, exec.ErrNotFound):
			return nil, nil
		case errors.Is(err, errOutputOver):
			return nil, tooLarge{}
		case err != nil:
			if _, oversized := errors.AsType[tooLarge](err); oversized {
				return nil, err
			}
			continue
		case out.Code == oversizedCode:
			if word, size, ok := strings.Cut(strings.TrimSpace(string(out.Stdout)), " "); ok && word == oversized {
				if length, err := strconv.ParseInt(strings.TrimSpace(size), 10, 64); err == nil {
					return nil, tooLarge{length}
				}
			}
			continue
		case out.Code != 0:
			continue
		}
		text := strings.TrimSpace(string(out.Stdout))
		if text == "" {
			continue
		}
		data, err := base64.StdEncoding.Strict().DecodeString(text)
		if err == nil && len(data) > maxSource {
			return nil, tooLarge{int64(len(data))}
		}
		if err == nil && len(data) > 0 {
			return data, nil
		}
	}
	return nil, nil
}

// preferred lists the clipboard MIME types Read takes, in selection priority order: every image type Made converts without
// ImageMagick.
var preferred = []string{"image/png", "image/jpeg", "image/bmp", "image/gif", "image/webp", "image/tiff", "image/avif", "image/heic",
	"image/heif", "image/x-icon", "image/vnd.microsoft.icon"}

// Preferred selects the highest-priority image MIME type from a newline- or space-separated list, or "" when it names none Read takes.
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
func offered(ctx context.Context, run Runner, list []string, get func(mime string) []string) ([]byte, error) {
	out, err := run(ctx, list, 3*time.Second)
	if err != nil || out.Code != 0 {
		return nil, nil
	}
	mime := Preferred(string(out.Stdout))
	if mime == "" {
		return nil, nil
	}
	read, err := run(ctx, get(mime), 5*time.Second)
	if errors.Is(err, errOutputOver) {
		return nil, tooLarge{}
	}
	if _, oversized := errors.AsType[tooLarge](err); oversized {
		return nil, err
	}
	if err != nil || read.Code != 0 {
		return nil, nil
	}
	if len(read.Stdout) > maxSource {
		return nil, tooLarge{int64(len(read.Stdout))}
	}
	return read.Stdout, nil
}

// signature is the PNG magic header.
var signature = []byte("\x89PNG\r\n\x1a\n")

// Made normalizes raw image bytes to a bounded PNG, falling back to ImageMagick when run is non-nil.
func Made(ctx context.Context, run Runner, data []byte) (Image, error) {
	if !bytes.HasPrefix(data, signature) {
		if _, width, height, err := pictures.Probe(data); err == nil && int64(width)*int64(height) > MaxPixels {
			return Image{}, tooManyPixels(width, height)
		}
		made, err := toPNG(data)
		if err != nil && run != nil {
			made, err = magick(ctx, run, data)
		}
		if err != nil {
			if _, oversized := errors.AsType[tooLarge](err); oversized {
				return Image{}, err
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
		return Image{}, tooManyPixels(config.Width, config.Height)
	}
	return Image{PNG: data, Width: config.Width, Height: config.Height}, nil
}

// tooManyPixels returns an error when image dimensions exceed MaxPixels.
func tooManyPixels(width, height int) error {
	return fmt.Errorf("The clipboard image is %d by %d pixels, over the image size limit.", width, height)
}

// toPNG decodes an image through the guarded pictures reader, which checks the header against MaxPixels before decoding and contains
// a decoder that panics on malformed input, and re-encodes it as PNG.
func toPNG(data []byte) ([]byte, error) {
	decoded, _, err := pictures.Read(data, MaxPixels)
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
			made, werr := written(out)
			if _, oversized := errors.AsType[tooLarge](werr); oversized {
				return nil, werr
			}
			if werr == nil && bytes.HasPrefix(made, signature) {
				return made, nil
			}
		}
	}
	return nil, errors.New("ImageMagick could not convert image to PNG")
}

// DataURL reports whether text is a base64-encoded image data URL: "data:image/<type>[;<parameter>...];base64,<payload>" with no white
// space inside. It is for a client program, which sends such a paste as AttachRequest.data_url instead of as message text.
func DataURL(text string) bool {
	text = strings.TrimSpace(text)
	head, _, found := strings.Cut(text, ",")
	return found && strings.HasPrefix(strings.ToLower(head), "data:image/") && strings.HasSuffix(strings.ToLower(head), ";base64") &&
		!strings.ContainsAny(text, " \t\r\n")
}

// byteOrderMark is the UTF-8 BOM stripped when checking for blank clipboard text.
const byteOrderMark = rune(0xFEFF)

// Usable reports whether clipboard text is worth pasting as text. Text is not usable when it is blank, holds a NUL, or holds more
// than two control characters other than tab, line feed and carriage return or replacement characters that are also more than 2
// percent of its UTF-16 code units. It is for a client program, which takes text that is not usable for the binary noise of an image
// pasted as text.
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
