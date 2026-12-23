package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// BodyCap is the maximum allowed response body size in bytes from a speech service.
const BodyCap = 16 << 20

// AudioCap is the maximum allowed audio stream download size in bytes from a speech service.
const AudioCap = 256 << 20

// Agent is the User-Agent header sent to speech services.
const Agent = "icebath/speech"

// Client returns an HTTP client configured with proxy and root CAs from env (or direct with system roots when env is nil).
// timeout bounds dial, TLS handshake, and response headers; httpx.Redirect blocks cross-origin credential and body forwarding.
func Client(env httpx.Env, timeout time.Duration) *http.Client {
	if env == nil {
		env = func(string) string { return "" }
	}
	transport := httpx.Transport(env).Clone()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: timeout})
	transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout = timeout, timeout
	return &http.Client{Transport: transport, CheckRedirect: httpx.Redirect}
}

// idleBody wraps a response body to fail reads if no bytes arrive within idle.
type idleBody struct {
	r    io.ReadCloser
	idle time.Duration
}

func (b idleBody) Read(p []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := b.r.Read(p)
		done <- result{n, err}
	}()
	select {
	case r := <-done:
		return r.n, r.err
	case <-time.After(b.idle):
		b.r.Close()
		return 0, fmt.Errorf("read timed out after %d seconds", int(b.idle.Seconds()))
	}
}

func (b idleBody) Close() error { return b.r.Close() }

// Send sends an HTTP request with headers via Client, applying timeout to connect, headers, and body read pauses.
// Unfollowed 3xx redirects are returned as responses and reported by Failed.
func Send(ctx context.Context, env httpx.Env, method, url string, body []byte, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", Agent)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := Client(env, timeout).Do(request)
	if err != nil {
		return nil, err
	}
	response.Body = idleBody{r: response.Body, idle: timeout}
	return response, nil
}

// PostJSON encodes payload to JSON and sends a POST request with a 60-second phase timeout.
func PostJSON(ctx context.Context, env httpx.Env, url string, payload any, headers map[string]string) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	merged := map[string]string{"Content-Type": "application/json"}
	for name, value := range headers {
		merged[name] = value
	}
	return Send(ctx, env, http.MethodPost, url, body, merged, 60*time.Second)
}

// StatusError represents an unsuccessful HTTP response with status details and body snippet.
type StatusError struct {
	Status int
	Reason string
	URL    string
	Body   string
	// Location stores the sanitized redirect target URL when redirected to another origin, or empty otherwise.
	Location string
}

func (e *StatusError) Error() string {
	kind := "Client"
	switch {
	case e.Status >= 500:
		kind = "Server"
	case e.Status < 400:
		kind = "Redirect"
	}
	message := fmt.Sprintf("%d %s Error: %s for url: %s", e.Status, kind, e.Reason, e.URL)
	if e.Location != "" {
		return message + ": redirected to " + e.Location +
			" on another origin without forwarding request body or credentials"
	}
	if detail := strings.TrimSpace(e.Body); detail != "" {
		message += ": " + Readable(detail)
	}
	return message
}

// HTTPStatus returns the status the service answered with.
func (e *StatusError) HTTPStatus() int { return e.Status }

// advised wraps an error with trailing user guidance.
type advised struct {
	error
	advice string
}

func (a *advised) Error() string { return strings.TrimRight(a.error.Error(), " ") + " " + a.advice }
func (a *advised) Unwrap() error { return a.error }

// Unkeyed appends advice to err when it represents an HTTP 401 or 403 authentication failure, leaving other errors unchanged.
// Unauthenticated requests often return a bare 401 without indicating which key to configure. The underlying error remains
// accessible via errors.As.
func Unkeyed(err error, advice string) error {
	if err == nil || advice == "" {
		return err
	}
	if _, already := errors.AsType[*advised](err); already {
		return err
	}
	var status interface{ HTTPStatus() int }
	if !errors.As(err, &status) || status.HTTPStatus() != http.StatusUnauthorized && status.HTTPStatus() != http.StatusForbidden {
		return err
	}
	return &advised{error: err, advice: advice}
}

// Readable replaces invalid UTF-8 bytes in text with the Unicode replacement character.
func Readable(text string) string {
	return strings.ToValidUTF8(text, "�")
}

// Failed reads and closes response.Body and returns a *StatusError for 3xx/4xx/5xx status codes, or nil for 2xx.
func Failed(response *http.Response) error {
	if response.StatusCode < 300 {
		return nil
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	reason := strings.TrimSpace(strings.TrimPrefix(response.Status, strconv.Itoa(response.StatusCode)))
	return &StatusError{Status: response.StatusCode, Reason: reason, URL: response.Request.URL.String(), Body: string(raw),
		Location: elsewhere(response)}
}

// elsewhere returns the sanitized Location URL for cross-origin redirects, or empty otherwise.
func elsewhere(response *http.Response) string {
	if response.StatusCode < 300 || response.StatusCode > 399 || response.Request == nil {
		return ""
	}
	target, err := response.Location()
	if err != nil || httpx.SameBaseOrigin(response.Request.URL.String(), target.String()) {
		return ""
	}
	shown := url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path}
	return shown.String()
}

// redactedURL returns address with only its scheme, host and path, since a query or a user part can carry a key.
func redactedURL(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return "the service"
	}
	shown := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}
	return shown.String()
}

// Body reads and closes response.Body up to limit bytes (or BodyCap when limit <= 0).
func Body(response *http.Response, label string, limit int) ([]byte, error) {
	if limit <= 0 {
		limit = BodyCap
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("%s response exceeds %d bytes.", label, limit)
	}
	return raw, nil
}

// Object decodes response.Body as a JSON object under BodyCap, returning an empty map for an empty body.
func Object(response *http.Response, label string) (map[string]any, error) {
	raw, err := Body(response, label, 0)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%s response is not a JSON object: %w", label, err)
	}
	return out, nil
}

// Save writes response.Body (under BodyCap) to path and closes the response.
func Save(response *http.Response, path, label string) (string, error) {
	data, err := Body(response, label, 0)
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", fmt.Errorf("%s did not return any audio", label)
	}
	return path, os.WriteFile(path, data, 0o644)
}

// Chunks iterates over body in pieces up to size bytes (exact size when fill is true, except the final piece) and closes body.
func Chunks(body io.ReadCloser, size int, fill bool) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		defer body.Close()
		buf := make([]byte, size)
		for {
			var n int
			var err error
			if fill {
				if n, err = io.ReadFull(body, buf); errors.Is(err, io.ErrUnexpectedEOF) {
					err = io.EOF
				}
			} else {
				n, err = body.Read(buf)
			}
			if n > 0 && !yield(append([]byte(nil), buf[:n]...), nil) {
				return
			}
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
		}
	}
}

// Part represents a field or file in a multipart form.
type Part struct {
	Name, Value string
	// File path to upload and optional MIME type (inferred via MediaType when empty).
	File, Type string
}

// mediaTypes maps audio and video file extensions to canonical MIME types across platforms.
var mediaTypes = sync.OnceValue(func() map[string]string {
	return map[string]string{
		".aac": "audio/aac", ".amr": "audio/amr", ".flac": "audio/flac", ".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".oga": "audio/ogg",
		".ogg": "audio/ogg", ".opus": "audio/opus", ".wav": "audio/vnd.wave", ".mp4": "video/mp4", ".mpeg": "video/mpeg", ".webm": "video/webm",
	}
})

// MediaType returns the MIME type for a file extension, falling back to the system MIME table or application/octet-stream.
func MediaType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if kind, ok := mediaTypes()[ext]; ok {
		return kind
	}
	if kind, _, err := mime.ParseMediaType(mime.TypeByExtension(ext)); err == nil && kind != "" {
		return kind
	}
	return "application/octet-stream"
}

// mimeQuoteEscaper escapes characters that cannot appear raw inside quoted MIME Content-Disposition parameters.
var mimeQuoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"", "\r", "%0D", "\n", "%0A")

// Form encodes parts as a multipart/form-data body and returns the payload and Content-Type header.
func Form(parts []Part) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		if p.File == "" {
			if err := w.WriteField(p.Name, p.Value); err != nil {
				return nil, "", err
			}
			continue
		}
		data, err := os.ReadFile(p.File)
		if err != nil {
			return nil, "", err
		}
		kind := p.Type
		if kind == "" {
			kind = MediaType(p.File)
		}
		kind = strings.NewReplacer("\r", "", "\n", "").Replace(kind)
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`,
			mimeQuoteEscaper.Replace(p.Name), mimeQuoteEscaper.Replace(filepath.Base(p.File))))
		header.Set("Content-Type", kind)
		part, err := w.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		part.Write(data)
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// Upload encodes parts as multipart/form-data and posts them via Send with timeout applied to each phase.
func Upload(ctx context.Context, env httpx.Env, url string, parts []Part, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	body, kind, err := Form(parts)
	if err != nil {
		return nil, err
	}
	merged := map[string]string{"Content-Type": kind}
	for name, value := range headers {
		merged[name] = value
	}
	return Send(ctx, env, http.MethodPost, url, body, merged, timeout)
}

// Failing returns a failure Transcript for err, showing only path for permission errors.
func Failing(err error, path, label string) Transcript {
	if errors.Is(err, os.ErrPermission) {
		return Failure("Permission denied: " + path)
	}
	return Failure(label + " failed: " + err.Error())
}

// Text formats value as JSON text, returning strings unchanged and nil as empty.
func Text(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

// Base64 decodes standard or URL-safe base64 text, ignoring whitespace and optional padding.
func Base64(text string) ([]byte, error) {
	out := make([]byte, 0, len(text)/4*3+3)
	var acc uint32
	n, last := 0, 0
	flush := func() {
		switch n {
		case 2:
			out = append(out, byte(acc>>4))
		case 3:
			out = append(out, byte(acc>>10), byte(acc>>2))
		}
		acc, n = 0, 0
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		var v byte
		switch {
		case c >= 'A' && c <= 'Z':
			v = c - 'A'
		case c >= 'a' && c <= 'z':
			v = c - 'a' + 26
		case c >= '0' && c <= '9':
			v = c - '0' + 52
		case c == '+' || c == '-':
			v = 62
		case c == '/' || c == '_':
			v = 63
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			continue
		case c == '=':
			if n == 1 {
				return nil, base64.CorruptInputError(last)
			}
			flush()
			continue
		default:
			return nil, base64.CorruptInputError(i)
		}
		acc, n, last = acc<<6|uint32(v), n+1, i
		if n == 4 {
			out, acc, n = append(out, byte(acc>>16), byte(acc>>8), byte(acc)), 0, 0
		}
	}
	if n == 1 {
		return nil, base64.CorruptInputError(last)
	}
	flush()
	return out, nil
}

// Base64Std leniently decodes standard base64 text, stripping non-alphabet characters and normalizing padding.
func Base64Std(text string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=' {
			return r
		}
		return -1
	}, text)
	if i := strings.IndexByte(clean, '='); i >= 0 {
		clean = clean[:i] + strings.Repeat("=", (4-i%4)%4)
	}
	data, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return nil, Misconfigured("Incorrect padding")
	}
	return data, nil
}

// Held reports whether a JSON value is non-empty (not null, false, 0, "", [], or {}).
func Held(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// Kind returns a human-readable type name for a JSON value used in schema mismatch errors.
func Kind(value any) string {
	switch value.(type) {
	case nil:
		return "nothing"
	case bool:
		return "true or false"
	case string:
		return "text"
	case float64, int, int64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any:
		return "a mapping"
	}
	return fmt.Sprintf("%T", value)
}
