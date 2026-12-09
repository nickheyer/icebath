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
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// BodyCap is the size limit, in bytes, for a reply body from a speech service
const BodyCap = 16 << 20

// Agent is the user agent that every speech service receives
const Agent = "icebath/speech"

// Client returns a client that goes through the proxy and authorities in the profile environment, or goes direct and trusts only the
// system authorities when env is nil. The connection, the TLS handshake and the first answer byte each get the timeout. The client
// follows redirects with httpx.Redirect, so the service headers, API keys among them, never reach another origin, and a redirect off the
// origin never sends the request body again
func Client(env httpx.Env, timeout time.Duration) *http.Client {
	if env == nil {
		env = func(string) string { return "" }
	}
	transport := httpx.Transport(env).Clone()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: timeout})
	transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout = timeout, timeout
	return &http.Client{Transport: transport, CheckRedirect: httpx.Redirect}
}

// idleBody is a reply body with reads that fail once no byte arrives within the idle window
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

// Send sends a request with the headers through Client. The timeout bounds the connection, the first answer byte and every quiet stretch
// in the body. A redirect that Client does not follow comes back as the answer, and Failed reports it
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

// PostJSON posts the payload as JSON with the headers through Send, with a 60 second bound on each phase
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

// StatusError is a failed reply, worded the way HTTP libraries word it, with the service message
type StatusError struct {
	Status int
	Reason string
	URL    string
	Body   string
	// Location is the redirect address when a redirect answer points to another origin, without its user info, query and fragment.
	// Otherwise it is empty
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
		return message + ": the service redirected the request to " + e.Location +
			" on another origin, which never gets the request body or the credentials"
	}
	if detail := strings.TrimSpace(e.Body); detail != "" {
		message += ": " + Readable(detail)
	}
	return message
}

// Readable returns the full text with every byte that is not UTF-8 shown as �, for example in the body of a failed reply.
func Readable(text string) string {
	return strings.ToValidUTF8(text, "�")
}

// Failed returns the failure for a 3xx, 4xx or 5xx reply after it reads and closes the body. It returns nil when the reply has another
// status. A 3xx reply reaching the caller is a redirect that the client did not follow: a redirect off the origin with the request body,
// or a redirect without an address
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

// elsewhere returns the redirect address in a redirect answer when that address is on another origin, without its user info, query and
// fragment. It returns an empty string for every other answer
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

// Body reads a reply body under the limit, or under BodyCap when the limit is zero or less, and closes the reply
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
		return nil, fmt.Errorf("%s response exceeds %d bytes", label, limit)
	}
	return raw, nil
}

// Object reads a reply body under BodyCap as a JSON object. An empty body gives an empty object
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

// Save writes a reply body under BodyCap to the file at path and closes the reply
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

// Chunks yields a reply body in pieces while they arrive, each up to size bytes. With fill set, every piece but the last has exactly size
// bytes. The body closes after the last piece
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

// Part is one field or file in a multipart form
type Part struct {
	Name, Value string
	// File is the file to upload under the name, and Type is its media type. MediaType guesses the type from the extension when Type is
	// empty
	File, Type string
}

// mediaTypes maps the audio and video file extensions that speech uploads to their media types, so the types match on every machine
var mediaTypes = map[string]string{
	".aac": "audio/aac", ".amr": "audio/amr", ".flac": "audio/flac", ".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".oga": "audio/ogg",
	".ogg": "audio/ogg", ".opus": "audio/opus", ".wav": "audio/vnd.wave", ".mp4": "video/mp4", ".mpeg": "video/mpeg", ".webm": "video/webm",
}

// MediaType returns the media type for a file by its extension. It uses the system table for an extension that mediaTypes lacks, and
// application/octet-stream for an unknown extension
func MediaType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if kind, ok := mediaTypes[ext]; ok {
		return kind
	}
	if kind, _, err := mime.ParseMediaType(mime.TypeByExtension(ext)); err == nil && kind != "" {
		return kind
	}
	return "application/octet-stream"
}

// Form builds the multipart body for the parts and returns it with its content type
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
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, p.Name, filepath.Base(p.File)))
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

// Upload posts the parts as a multipart form with the headers through Send, and the timeout bounds each phase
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

// Failing returns the transcript for a failed transcription. A permission error shows only the file path
func Failing(err error, path, label string) Transcript {
	if errors.Is(err, os.ErrPermission) {
		return Failure("Permission denied: " + path)
	}
	return Failure(label + " failed: " + err.Error())
}

// Text returns a value as JSON text, and a string unchanged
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

// Base64 decodes base64 text in the standard or the URL alphabet, the way services send audio. It skips white space, and the padding is
// optional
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

// Base64Std decodes base64 text in the standard alphabet leniently. It drops every other character and completes the padding after the
// first padding sign. It refuses text that ends inside a quantum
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

// Held reports whether a JSON value has content: it is not null, false, zero, empty text, an empty list or an empty object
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

// Kind returns the kind name that a refusal uses for a JSON value in a reply with the wrong shape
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
