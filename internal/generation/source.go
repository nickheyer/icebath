package generation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Refusal is an input or configuration error returned directly to the model.
type Refusal struct{ Text string }

func (e *Refusal) Error() string { return e.Text }

// ErrUnsafe indicates a URL failed SSRF validation.
var ErrUnsafe = errors.New("URL failed the SSRF safety check")

// Remote reports whether source is an HTTP(S) URL or data URL rather than a local path.
func Remote(source string) bool {
	lower := strings.ToLower(strings.TrimSpace(source))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:")
}

// DataURL encodes data as a base64 data URL with the given MIME type.
func DataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// Inline decodes a base64 data URL into its bytes and lowercase MIME type.
func Inline(source string) ([]byte, string, error) {
	header, payload, ok := strings.Cut(strings.TrimSpace(source), ",")
	if !ok || !strings.HasPrefix(strings.ToLower(header), "data:") {
		return nil, "", &Refusal{"Image data URL is missing a comma separator"}
	}
	if !strings.Contains(strings.ToLower(header), ";base64") {
		return nil, "", &Refusal{"data: URL must be base64-encoded"}
	}
	declared, _, _ := strings.Cut(header[len("data:"):], ";")
	data, err := Base64(payload)
	if err != nil {
		return nil, "", &Refusal{"invalid base64 in data: URL: " + err.Error()}
	}
	return data, strings.ToLower(strings.TrimSpace(declared)), nil
}

// Sniff detects the MIME type from image magic bytes, or returns an empty string.
func Sniff(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case bytes.HasPrefix(data, []byte("BM")):
		return "image/bmp"
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return "image/tiff"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1":
			return "image/heic"
		}
	case bytes.Contains(bytes.ToLower(data[:min(len(data), 4096)]), []byte("<svg")):
		return "image/svg+xml"
	}
	return ""
}

// TypeOf returns the MIME type inferred from a filename extension.
func TypeOf(name string) string {
	kind, _, _ := strings.Cut(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), ";")
	return strings.TrimSpace(kind)
}

// Local reads a local file path up to maxSource bytes after expanding ~ and running Job.Guard.
func (j *Job) Local(path string) ([]byte, error) {
	path = fsx.ExpandHome(strings.TrimSpace(path))
	if refusal := j.Unreadable(path); refusal != "" {
		return nil, &Refusal{refusal}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, &Refusal{"Image input path does not exist or is not a file: " + path}
	}
	if info.Size() > maxSource {
		return nil, &Refusal{fmt.Sprintf("Image input file exceeds the %dMB cap: %s", maxSource>>20, path)}
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSource+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSource {
		return nil, &Refusal{fmt.Sprintf("Image input file exceeds the %dMB cap: %s", maxSource>>20, path)}
	}
	return data, nil
}

// Fetch downloads up to max bytes from an SSRF-safe HTTP(S) URL.
func (j *Job) Fetch(ctx context.Context, address string, timeout time.Duration, max int64) ([]byte, error) {
	if !web.SafeURL(j.Config, address) {
		return nil, ErrUnsafe
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := web.Client(j.Config, timeout, true).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return nil, Status(response.StatusCode, response.Request.URL.String())
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, max+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("Image URL returned 0 bytes: " + address)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("Image URL exceeds %dMB cap: %s", max>>20, address)
	}
	return data, nil
}

// Read loads bytes and a filename from an HTTP(S) URL, data URL, or local file path.
func (j *Job) Read(ctx context.Context, source string) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	lower := strings.ToLower(source)
	switch {
	case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
		data, err := j.Fetch(ctx, source, 60*time.Second, maxSource)
		if errors.Is(err, ErrUnsafe) {
			return nil, "", &Refusal{"Image reference URL failed the SSRF safety check: " + source}
		}
		if err != nil {
			return nil, "", err
		}
		at, _, _ := strings.Cut(source, "?")
		return data, cmp.Or(at[strings.LastIndex(at, "/")+1:], "image.png"), nil
	case strings.HasPrefix(lower, "data:"):
		data, declared, err := Inline(source)
		if err != nil {
			return nil, "", err
		}
		_, extension, _ := strings.Cut(declared, "/")
		return data, "image." + cmp.Or(extension, "png"), nil
	}
	data, err := j.Local(source)
	if err != nil {
		return nil, "", err
	}
	name := filepath.Base(source)
	if name == "." || name == string(filepath.Separator) {
		name = "image.png"
	}
	return data, name, nil
}

// maxSource caps the size of in-memory image source reads.
const maxSource = 50 << 20

// Unreadable returns a refusal message from Job.Guard if path cannot be read.
func (j *Job) Unreadable(path string) string {
	if j.Guard == nil {
		return ""
	}
	return j.Guard(path)
}

// JobID trims an upstream job identifier and rejects empty, dot-segment, or path-traversing values.
func JobID(service, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#%\r\n") {
		return "", fmt.Errorf("%s returned an invalid job ID %q.", service, id)
	}
	return id, nil
}
