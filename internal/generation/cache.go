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
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Generated is the profile folder for the files that the generation services make. It sits under the cache folder that a sandbox gets
const Generated = "cache/generated"

// maxRedirects is the maximum number of redirects that one download follows
const maxRedirects = 5

// store sets how the cache keeps and fetches the files for one kind
type store struct {
	folder string
	// types maps each accepted content type to its file extension, and extensions lists the address endings that set the extension when
	// the content type is unknown
	types      map[string]string
	extensions []string
	fallback   string
	label      string
	// empty is the failure text for a download with no bytes. The text has {url} where the address goes
	empty   string
	timeout time.Duration
	max     int64
}

// stores maps each kind to its cache settings
var stores = map[Kind]store{
	Image: {folder: "images", types: map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/jpg": "jpg", "image/webp": "webp", "image/gif": "gif"},
		extensions: []string{"png", "jpg", "jpeg", "webp", "gif"}, fallback: "png", label: "Image", empty: "Image at {url} returned 0 bytes, so it was not cached.",
		timeout: 60 * time.Second, max: 25 << 20},
	Video: {folder: "videos", types: map[string]string{"video/mp4": "mp4", "video/webm": "webm", "video/quicktime": "mov", "video/x-matroska": "mkv"},
		extensions: []string{"mp4", "webm", "mov", "mkv"}, fallback: "mp4", label: "Video", empty: "Video at {url} was empty (0 bytes).",
		timeout: 180 * time.Second, max: 200 << 20},
}

// Dir returns the profile folder that keeps the generated files for the kind, and creates the folder when it is missing
func Dir(cfg *config.Config, kind Kind) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Generated), stores[kind].folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// path returns a new cache file path for the kind. The file name has the prefix, the time and a random suffix
func (j *Job) path(kind Kind, prefix, extension string) (string, error) {
	dir, err := Dir(j.Config, kind)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%s_%s.%s", safe(prefix), time.Now().Format("20060102_150405"), strs.Random(4), extension)), nil
}

// safe returns the prefix with each character other than a letter, a digit, a dash, a dot or an underscore turned into an underscore. A
// prefix that is empty or has only dots and underscores becomes media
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

// Save writes the bytes to a new cache file for the kind and returns the file path
func (j *Job) Save(kind Kind, data []byte, prefix, extension string) (string, error) {
	path, err := j.path(kind, prefix, extension)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// Unpack decodes the base64 data and saves the bytes with Save
func (j *Job) Unpack(kind Kind, b64, prefix, extension string) (string, error) {
	data, err := Base64(b64)
	if err != nil {
		return "", err
	}
	return j.Save(kind, data, prefix, extension)
}

// Base64 decodes base64 text in the standard or the URL-safe alphabet, with or without padding, and skips white space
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

// Picture keeps a picture from an images API reply in the cache and returns the file path. It saves the base64 data when the reply has
// it, and otherwise downloads the address with Download, returning the address itself when the download fails. It returns a call failure
// when the base64 data or a data URL address cannot be saved, or when the reply has neither field. label is the service name that the
// model reads, and origin is the API address that Fetch.Origin takes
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

// Fetch sets how one download runs. A zero Timeout or Max takes the store default for the kind
type Fetch struct {
	// Prefix starts the cache file name. An empty Prefix uses the kind
	Prefix  string
	Timeout time.Duration
	Max     int64
	// Headers go with the first request only, and only when its address has the same origin as Origin. A redirect target never gets
	// them, on that origin or off it
	Headers map[string]string
	// Strict refuses a reply with a content type that the kind does not accept
	Strict bool
	// Origin is the API base address for the call. A request to an address with the same origin (httpx.SameBaseOrigin: the scheme, the
	// host and the effective port) skips the private address checks and keeps only the cloud metadata check, because icebath calls that
	// service there already
	Origin string
}

// Download streams an address from a service reply into a new cache file for the kind and returns the file path. It decodes a data URL
// into the file. Download follows up to 5 redirects itself, because it checks each hop before it connects, and its clients never follow
// a redirect. A hop with the same origin as f.Origin passes the cloud metadata check, and every other hop passes web.SafeURL, which
// refuses private addresses unless the settings allow them. Only the first request gets f.Headers, and only when its address has the
// same origin as f.Origin. Each later hop gets the httpx.Redirect rule for the first address, so once the chain leaves the first origin,
// every hop loses the first address's user info and credential query parameters. A failed download removes its partial file
func (j *Job) Download(ctx context.Context, kind Kind, raw string, f Fetch) (string, error) {
	s := stores[kind]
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
			client = &http.Client{Transport: httpx.Transport(j.Config.Getenv), Timeout: f.Timeout,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
		// Only the first request gets the headers. Each later hop gets the shared redirect rule for the first address, which removes the
		// first address's user info and credential query parameters from every hop after the chain leaves the first origin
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

// keep writes the reply body to a new cache file for the kind under the size cap and returns the file path. The content type sets the
// file extension, and the address ending sets it when the content type is unknown. A failed status, an oversized body and an empty body
// are errors, and keep removes the partial file for them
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

// Status returns the error for a failed reply status, worded like the Python requests library that the model knows. The error shows the
// address without its password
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
