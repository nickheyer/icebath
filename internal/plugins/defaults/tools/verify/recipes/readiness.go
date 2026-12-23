package recipes

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// probeTimeout is the per-operation timeout for readiness HTTP requests.
const probeTimeout = 5 * time.Second

// timedConn enforces probeTimeout on every Read and Write.
type timedConn struct {
	net.Conn
}

func (c timedConn) Read(p []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(probeTimeout))
	return c.Conn.Read(p)
}

func (c timedConn) Write(p []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(probeTimeout))
	return c.Conn.Write(p)
}

// dialError distinguishes TCP connection failures from post-connect HTTP errors.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

// probeClient builds an HTTP client configured with env proxies/CAs that stops redirects across hosts or loops.
func probeClient(env httpx.Env) *http.Client {
	dial := httpx.Dialing(&net.Dialer{Timeout: probeTimeout})
	transport := &http.Transport{
		Proxy:             httpx.Proxy(env),
		TLSClientConfig:   &tls.Config{RootCAs: httpx.Roots(env), MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, &dialError{err}
			}
			return timedConn{conn}, nil
		},
	}
	return &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		target := req.URL.String()
		visits, distinct := 0, map[string]bool{}
		for _, prior := range via[1:] {
			distinct[prior.URL.String()] = true
			if prior.URL.String() == target {
				visits++
			}
		}
		if visits >= 4 || len(distinct) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// checkURL validates the port and request path of a readiness probe URL.
func checkURL(url string) error {
	rest := strings.TrimPrefix(url, "http://")
	host, path := rest, "/"
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		if port := host[i+1:]; port != "" && strings.Trim(port, "0123456789") != "" {
			return fmt.Errorf("Port %s in readiness URL is not numeric.", port)
		}
	}
	if i := strings.IndexByte(path, '#'); i >= 0 {
		path = path[:i]
	}
	for i, c := range []rune(path) {
		switch {
		case c <= 0x20 || c == 0x7f:
			return fmt.Errorf("Path %s in readiness URL contains whitespace or control characters.", path)
		case c > 0x7f:
			return fmt.Errorf("Path in readiness URL contains disallowed character %c at index %d.", c, i)
		}
	}
	return nil
}

// poll probes url until it receives any HTTP response or wait expires, returning (ready, statusCode, lastError).
func poll(ctx context.Context, env httpx.Env, url string, wait, interval time.Duration) (bool, *int, string) {
	client := probeClient(env)
	deadline := time.Now().Add(wait)
	failure := ""
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, nil, err.Error()
		}
		req.Header.Set("User-Agent", "icebath-verify")
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			status := resp.StatusCode
			return true, &status, ""
		}
		failure = reason(err)
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
	return false, nil, failure
}

// reason returns a concise error description for a failed readiness probe.
func reason(err error) string {
	if dial, ok := errors.AsType[*dialError](err); ok {
		err = dial.err
	}
	var errno syscall.Errno
	var timeout net.Error
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return "request timed out"
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed without response"
	case errors.As(err, &errno):
		return errno.Error()
	}
	return err.Error()
}
