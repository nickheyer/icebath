package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// DestinationError reports a disallowed credential destination URL (non-retryable).
type DestinationError struct{ *CredentialError }

func (e *DestinationError) Unwrap() error { return e.CredentialError }

func destinationError(message string) *DestinationError {
	return &DestinationError{&CredentialError{Message: message}}
}

// DisplayURL returns raw with any embedded userinfo stripped for safe error display.
func DisplayURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		if head, tail, found := strings.Cut(raw, "//"); found {
			return head + "//" + tail[strings.LastIndexByte(tail, '@')+1:]
		}
		return raw[strings.LastIndexByte(raw, '@')+1:]
	}
	if parsed.User == nil {
		return raw
	}
	parsed.User = nil
	return parsed.String()
}

// checkedURL validates that raw is an HTTPS URL (or HTTP on localhost/loopback) without userinfo, query, or fragment.
func checkedURL(raw, variable string) (string, error) {
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Port() != "" {
		if port, perr := strconv.Atoi(parsed.Port()); perr != nil || port > 65535 {
			err = errors.New("port must be between 0 and 65535")
		}
	}
	if err != nil {
		return "", destinationError(fmt.Sprintf("%s is set to %s, which is not a valid URL: %v.", variable, strconv.Quote(DisplayURL(raw)), err))
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", destinationError(fmt.Sprintf("%s is set to %s, which is missing a host.", variable, strconv.Quote(DisplayURL(raw))))
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.ForceQuery {
		return "", destinationError(variable + " must not include userinfo, a query string (?), or a fragment (#).")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "https" || scheme == "http" && loopback(host) {
		return raw, nil
	}
	if scheme == "" {
		scheme = "none"
	}
	return "", destinationError(fmt.Sprintf("%s must use https:// (plain http:// is allowed only for localhost, 127.0.0.1, or ::1), got %s://%s.", variable, scheme, host))
}

// loopback reports whether host is "localhost" or a zone-less loopback IP address.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && !strings.Contains(host, "%") && ip.IsLoopback()
}

// credentialed returns an HTTP client configured with env's proxy/TLS settings that does not follow redirects.
func credentialed(env Env) *http.Client {
	return &http.Client{
		Transport:     httpx.Transport(httpx.Env(env)),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// deadlineBody cancels the request timeout context once the response body is closed.
type deadlineBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *deadlineBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// send executes an authenticated request within timeout, rejecting HTTP redirects to protect credentials.
func send(req *http.Request, env Env, timeout time.Duration) (*http.Response, error) {
	lease(req.Context(), timeout)
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	resp, err := credentialed(env).Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		resp.Body.Close()
		cancel()
		return nil, destinationError(fmt.Sprintf("%s returned HTTP %d redirecting to %s. icebath does not follow redirects with credentials, "+
			"so configure the final URL directly.", req.URL.String(), resp.StatusCode, strconv.Quote(DisplayURL(resp.Header.Get("Location")))))
	}
	resp.Body = &deadlineBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}
