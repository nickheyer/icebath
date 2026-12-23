package web

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// patience is the per-request timeout and the wait limit for one batch of engines.
const patience = 10 * time.Second

// maxBody is the maximum number of response bytes read per page.
const maxBody = 64 << 20

var (
	errSlow     = fmt.Errorf("timed out after %s", patience)
	errTooLarge = errors.New("The search response is larger than 64 MB, so it was not read.")
)

// browser is an HTTP client for one search engine, using an impersonated browser profile and cookie jar.
type browser struct {
	client *http.Client
	header http.Header
}

// newBrowser returns a browser client for one search using the given transport.
// Cross-origin redirects strip credentials, Referer, and request bodies, and must pass web.SafeURL.
// Unproxied cross-origin hops use web.Configured to validate dialed addresses; proxied searches route all hops through the proxy.
func newBrowser(cfg *config.Config, connections *http.Transport, proxied bool) *browser {
	jar, _ := cookiejar.New(nil)
	var client *http.Client
	if proxied {
		client = &http.Client{Transport: connections}
	} else {
		client = web.Configured(cfg, connections)
	}
	client.Jar = jar
	follow := httpx.Redirecting(func(string) bool { return true })
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		// Validate the redirect target URL before httpx.Redirecting strips cross-origin headers.
		target := next.URL.String()
		if err := follow(next, via); err != nil {
			return err
		}
		if httpx.SameBaseOrigin(via[0].URL.String(), target) || web.SafeURL(cfg, target) {
			return nil
		}
		return &web.BlockedError{Message: "Blocked redirect to " + next.URL.Host +
			", which is a private, internal, or unverifiable address."}
	}
	return &browser{client: client, header: impersonate()}
}

// cookies stores cookie pairs in the client jar for site.
func (b *browser) cookies(site string, pairs [][2]string) {
	address, _ := url.Parse(site)
	cookies := make([]*http.Cookie, len(pairs))
	for i, pair := range pairs {
		cookies[i] = &http.Cookie{Name: pair[0], Value: pair[1]}
	}
	b.client.Jar.SetCookies(address, cookies)
}

// page fetches address and returns the response body for HTTP 200, or an empty string for other status codes.
func (b *browser) page(ctx context.Context, method, address string, params, form [][2]string) (string, error) {
	status, text, err := b.send(ctx, method, address, params, form)
	if err != nil || status != http.StatusOK {
		return "", err
	}
	return text, nil
}

// send executes an HTTP request with optional query params and form body, following redirects and returning the status and decoded text.
func (b *browser) send(ctx context.Context, method, address string, params, form [][2]string) (int, string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, patience, errSlow)
	defer cancel()
	if len(params) > 0 {
		separator := "?"
		if strings.Contains(address, "?") {
			separator = "&"
		}
		address += separator + encode(params)
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(encode(form))
	}
	request, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return 0, "", err
	}
	request.Header = b.header.Clone()
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	response, err := b.client.Do(request)
	if err != nil {
		return 0, "", failed(ctx, method, address, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return 0, "", failed(ctx, method, address, err)
	}
	if len(raw) > maxBody {
		return 0, "", errTooLarge
	}
	data, err := decode(response.Header, raw)
	if err != nil {
		return 0, "", err
	}
	return response.StatusCode, strings.ToValidUTF8(string(web.Decoded(response.Header.Get("Content-Type"), data)), "\uFFFD"), nil
}

// failed wraps a request error as a *url.Error, reporting errSlow if the per-request timeout expired.
func failed(ctx context.Context, method, address string, err error) error {
	_, wrapped := errors.AsType[*url.Error](err)
	switch {
	case errors.Is(context.Cause(ctx), errSlow):
		err = errSlow
	case wrapped:
		return err
	}
	return &url.Error{Op: strs.Capital(strings.ToLower(method)), URL: address, Err: err}
}

// decode reverses Content-Encoding layers in reverse order until an unsupported encoding is reached.
func decode(header http.Header, body []byte) ([]byte, error) {
	var codings []string
	for _, value := range header.Values("Content-Encoding") {
		for coding := range strings.SplitSeq(value, ",") {
			if coding = strings.ToLower(strings.TrimSpace(coding)); coding != "" && coding != "identity" {
				codings = append(codings, coding)
			}
		}
	}
	if len(codings) > 4 {
		return nil, fmt.Errorf("The search response used too many Content-Encoding layers (%d).", len(codings))
	}
	known := decoders()
	for _, coding := range slices.Backward(codings) {
		open, ok := known[coding]
		if !ok {
			break
		}
		reader, err := open(bytes.NewReader(body))
		if err == nil {
			body, err = io.ReadAll(io.LimitReader(reader, maxBody+1))
			reader.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("Could not decode the %s search response: %w", coding, err)
		}
		if len(body) > maxBody {
			return nil, errTooLarge
		}
	}
	return body, nil
}

// decoders maps supported Content-Encoding names to reader constructors, built on first use.
var decoders = sync.OnceValue(func() map[string]func(io.Reader) (io.ReadCloser, error) {
	return map[string]func(io.Reader) (io.ReadCloser, error){
		"gzip":    gunzip,
		"x-gzip":  gunzip,
		"deflate": inflate,
		"br": func(r io.Reader) (io.ReadCloser, error) {
			return io.NopCloser(brotli.NewReader(r)), nil
		},
		"zstd": func(r io.Reader) (io.ReadCloser, error) {
			decoder, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, err
			}
			return decoder.IOReadCloser(), nil
		},
	}
})

func gunzip(r io.Reader) (io.ReadCloser, error) {
	return gzip.NewReader(r)
}

// inflate decodes zlib-wrapped deflate streams when a valid zlib header is present, or raw deflate otherwise.
func inflate(r io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(r)
	if head, err := buffered.Peek(2); err == nil && head[0]&0x0f == 8 && head[0]>>4 <= 7 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0 {
		return zlib.NewReader(buffered)
	}
	return flate.NewReader(buffered), nil
}

// encode serializes key-value pairs in order as application/x-www-form-urlencoded data.
func encode(pairs [][2]string) string {
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		parts[i] = escape(pair[0], "*-._", true) + "=" + escape(pair[1], "*-._", true)
	}
	return strings.Join(parts, "&")
}

// quote percent-encodes text while preserving slashes and unreserved characters.
func quote(text string) string {
	return escape(text, "_.-~/", false)
}

// escape percent-encodes bytes except ASCII alphanumerics and characters in keep, encoding spaces as '+' when plus is true.
func escape(text, keep string, plus bool) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', strings.IndexByte(keep, c) >= 0:
			b.WriteByte(c)
		case c == ' ' && plus:
			b.WriteByte('+')
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
