package generation

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Generated is the profile subdirectory for generated media files inside the sandboxed cache directory.
const Generated = "cache/generated"

// maxRedirects caps how many HTTP redirects Download follows.
const maxRedirects = 5

// store defines cache storage and download limits for a media kind.
type store struct {
	folder string
	// types maps accepted MIME types to file extensions, and extensions lists fallback URL suffixes.
	types      map[string]string
	extensions []string
	fallback   string
	label      string
	// empty is the error template for 0-byte downloads, with {url} as the URL placeholder.
	empty   string
	timeout time.Duration
	max     int64
}

// stores configures cache behavior per media kind.
var stores = sync.OnceValue(func() map[Kind]store {
	return map[Kind]store{
		Image: {folder: "images", types: map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/jpg": "jpg", "image/webp": "webp", "image/gif": "gif"},
			extensions: []string{"png", "jpg", "jpeg", "webp", "gif"}, fallback: "png", label: "Image", empty: "Image at {url} returned 0 bytes, so it was not cached.",
			timeout: 60 * time.Second, max: 25 << 20},
		Video: {folder: "videos", types: map[string]string{"video/mp4": "mp4", "video/webm": "webm", "video/quicktime": "mov", "video/x-matroska": "mkv"},
			extensions: []string{"mp4", "webm", "mov", "mkv"}, fallback: "mp4", label: "Video", empty: "Video at {url} was empty (0 bytes).",
			timeout: 180 * time.Second, max: MaxVideo},
	}
})

// Dir returns the profile directory for kind's generated files, creating it if missing.
func Dir(cfg *config.Config, kind Kind) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Generated), stores()[kind].folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// path builds a unique cache file path for kind using prefix, timestamp, and a random suffix.
func (j *Job) path(kind Kind, prefix, extension string) (string, error) {
	dir, err := Dir(j.Config, kind)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%s_%s.%s", safe(prefix), time.Now().Format("20060102_150405"), strs.Random(4), extension)), nil
}

// safe sanitizes prefix to safe filename characters, defaulting to "media" if empty or only dots and underscores.
func safe(prefix string) string {
	prefix = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, prefix)
	if strings.Trim(prefix, "._") == "" {
		return "media"
	}
	return prefix
}

// Save writes data to a new cache file for kind and returns its path, refusing payloads larger than the kind's byte cap.
func (j *Job) Save(kind Kind, data []byte, prefix, extension string) (string, error) {
	s := stores()[kind]
	if s.max > 0 && int64(len(data)) > s.max {
		return "", fmt.Errorf("%s exceeds the %dMB cap, so it was not cached.", s.label, s.max>>20)
	}
	path, err := j.path(kind, prefix, extension)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// Unpack decodes base64 data and saves it to a new cache file for kind.
func (j *Job) Unpack(kind Kind, b64, prefix, extension string) (string, error) {
	data, err := Base64(b64)
	if err != nil {
		return "", err
	}
	return j.Save(kind, data, prefix, extension)
}

// Base64 decodes standard or URL-safe base64 text, ignoring whitespace and optional padding.
func Base64(text string) ([]byte, error) {
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return -1
		case r == '-':
			return '+'
		case r == '_':
			return '/'
		}
		return r
	}, text)
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(text, "="))
}

// Picture caches a generated image from base64 data or a URL and returns the file path.
// For non-data URLs that fail to download, it falls back to returning the original URL.
func (j *Job) Picture(ctx context.Context, call Call, b64, address, prefix, label, origin string) (string, *Result) {
	switch {
	case b64 != "":
		path, err := j.Unpack(Image, b64, prefix, "png")
		if err != nil {
			failure := call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
			return "", &failure
		}
		return path, nil
	case address != "":
		path, err := j.Download(ctx, Image, address, Fetch{Prefix: prefix, Origin: origin})
		if err != nil && strings.HasPrefix(address, "data:") {
			failure := call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
			return "", &failure
		}
		if err != nil {
			log.Warn().Msgf("%s image URL %s could not be cached (%v), falling back to bare URL.", label, address, err)
			return address, nil
		}
		return path, nil
	}
	failure := call.Fail(label+" response contained neither b64_json nor URL", "empty_response")
	return "", &failure
}

// Fetch configures a media download. Zero Timeout or Max values use the kind's defaults.
type Fetch struct {
	// Prefix starts the cached filename, defaulting to the media kind.
	Prefix  string
	Timeout time.Duration
	Max     int64
	// Headers are sent only on the initial request if its URL shares Origin's base origin (redirects never receive them).
	Headers map[string]string
	// Strict rejects responses with a Content-Type not in the kind's accepted list.
	Strict bool
	// Origin is the service's API base URL. Matching requests bypass private-IP SSRF checks (keeping cloud metadata blocks).
	Origin string
}

// Download decodes a data URL or fetches raw over HTTP(S) into a new cache file for kind, cleaning up partial files on error.
// It manually follows up to 5 redirects, checking SSRF rules per hop and stripping credentials and custom headers on cross-origin hops.
func (j *Job) Download(ctx context.Context, kind Kind, raw string, f Fetch) (string, error) {
	s := stores()[kind]
	if f.Prefix == "" {
		f.Prefix = string(kind)
	}
	if f.Timeout <= 0 {
		f.Timeout = s.timeout
	}
	if f.Max <= 0 {
		f.Max = s.max
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "data:") {
		data, declared, err := Inline(raw)
		if err != nil {
			return "", err
		}
		if int64(len(data)) > f.Max {
			return "", fmt.Errorf("%s data URL exceeds the %dMB cap, so it was not cached.", s.label, f.Max>>20)
		}
		extension, ok := s.types[declared]
		if !ok {
			extension = s.fallback
		}
		return j.Save(kind, data, f.Prefix, extension)
	}
	current := raw
	var via []*http.Request
	for range maxRedirects + 1 {
		var client *http.Client
		own := httpx.SameBaseOrigin(f.Origin, current)
		if own {
			if web.AlwaysBlocked(current) {
				return "", fmt.Errorf("%s URL targets an always-blocked address: %s", s.label, current)
			}
			client = web.Guarded(j.Config, f.Timeout, false, web.Policy{Private: true})
		} else {
			if !web.SafeURL(j.Config, current) {
				return "", fmt.Errorf("%s URL failed the SSRF safety check: %s", s.label, current)
			}
			client = web.Client(j.Config, f.Timeout, false)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", err
		}
		// Attach custom headers only on the initial same-origin request, and apply httpx.Redirect rules to subsequent hops.
		switch {
		case len(via) > 0:
			if err := httpx.Redirect(request, via); err != nil {
				return "", err
			}
		case own:
			for name, value := range f.Headers {
				request.Header.Set(name, value)
			}
		}
		via = append(via, request)
		response, err := client.Do(request)
		if err != nil {
			return "", err
		}
		switch response.StatusCode {
		case 301, 302, 303, 307, 308:
			location := response.Header.Get("Location")
			response.Body.Close()
			if location == "" {
				return "", fmt.Errorf("%s download redirected without a Location: %s", s.label, current)
			}
			next, err := response.Request.URL.Parse(location)
			if err != nil {
				return "", err
			}
			current = next.String()
			continue
		}
		path, err := j.keep(kind, s, f, raw, response.Request.URL.String(), response)
		response.Body.Close()
		return path, err
	}
	return "", fmt.Errorf("%s download exceeded %d redirects: %s", s.label, maxRedirects, raw)
}

// keep streams the response body to a new cache file, determining the extension from Content-Type or URL suffix.
func (j *Job) keep(kind Kind, s store, f Fetch, original, current string, response *http.Response) (string, error) {
	if response.StatusCode < 200 || response.StatusCode > 299 {
		io.Copy(io.Discard, response.Body)
		return "", Status(response.StatusCode, current)
	}
	mime, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	extension, known := s.types[mime]
	if f.Strict && !known {
		return "", fmt.Errorf("%s download returned unexpected Content-Type %s", s.label, strs.Filled(mime, "(missing)"))
	}
	if !known {
		extension = s.fallback
		at, _, _ := strings.Cut(strings.ToLower(current), "?")
		for _, candidate := range s.extensions {
			if strings.HasSuffix(at, "."+candidate) {
				extension = strings.Replace(candidate, "jpeg", "jpg", 1)
				break
			}
		}
	}
	path, err := j.path(kind, f.Prefix, extension)
	if err != nil {
		return "", err
	}
	file, err := os.Create(path)
	if err != nil {
		return "", err
	}
	written, err := io.Copy(file, io.LimitReader(response.Body, f.Max+1))
	if closed := file.Close(); err == nil {
		err = closed
	}
	switch {
	case err != nil:
	case written > f.Max:
		err = fmt.Errorf("%s at %s exceeds the %dMB cap, so it was not cached.", s.label, original, f.Max>>20)
	case written == 0:
		err = errors.New(strings.ReplaceAll(s.empty, "{url}", original))
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// Status formats an HTTP error with a redacted URL.
func Status(code int, address string) error {
	class := "unexpected status"
	switch code / 100 {
	case 3:
		class = "redirect"
	case 4:
		class = "client error"
	case 5:
		class = "server error"
	}
	if u, err := url.Parse(address); err == nil {
		address = u.Redacted()
	}
	return fmt.Errorf("%s %d %s for %s", class, code, http.StatusText(code), address)
}
