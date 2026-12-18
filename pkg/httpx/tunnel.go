package httpx

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// tunnelPort is the default proxy port when a proxy URL omits one, matching gRPC.
const tunnelPort = "443"

// TunnelProxy returns the HTTPS proxy URL for address from env (checking HTTPS_PROXY and NO_PROXY, ignoring ALL_PROXY and CGI requests to
// match gRPC).
func TunnelProxy(env Env, address string) (*url.URL, error) {
	settings := &httpproxy.Config{HTTPSProxy: env.first("HTTPS_PROXY", "https_proxy"), NoProxy: env.first("NO_PROXY", "no_proxy"),
		CGI: env("REQUEST_METHOD") != ""}
	return settings.ProxyFunc()(&url.URL{Scheme: "https", Host: address})
}

// DialTunnel opens a TCP connection to proxy via Dialing (defaulting to port 443) and sends an HTTP CONNECT request for address with
// agent and Basic Proxy-Authorization if configured.
func DialTunnel(ctx context.Context, dialer *net.Dialer, proxy *url.URL, address, agent string) (net.Conn, error) {
	at := proxy.Host
	if _, _, err := net.SplitHostPort(at); err != nil {
		at = net.JoinHostPort(strings.Trim(at, "[]"), tunnelPort)
	}
	conn, err := Dialing(dialer)(ctx, "tcp", at)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stopCancel()
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: address}, Header: http.Header{"User-Agent": {agent}}}
	if user := proxy.User; user != nil {
		password, _ := user.Password()
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	if err := request.Write(conn); err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("proxy %s CONNECT for %s canceled: %w", proxy.Host, address, ctx.Err())
		}
		return nil, fmt.Errorf("proxy %s failed to send CONNECT for %s: %w", proxy.Host, address, err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("proxy %s CONNECT for %s canceled: %w", proxy.Host, address, ctx.Err())
		}
		return nil, fmt.Errorf("proxy %s failed to respond to CONNECT for %s: %w", proxy.Host, address, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("proxy %s rejected CONNECT for %s: %s", proxy.Host, address, response.Status)
	}
	if !stopCancel() {
		conn.Close()
		return nil, fmt.Errorf("proxy %s CONNECT for %s canceled: %w", proxy.Host, address, ctx.Err())
	}
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &tunneled{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// tunneled wraps a connection with buffered bytes already read from the proxy response.
type tunneled struct {
	net.Conn
	reader *bufio.Reader
}

func (t *tunneled) Read(p []byte) (int, error) {
	return t.reader.Read(p)
}
