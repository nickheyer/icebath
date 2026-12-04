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

// Port of a proxy whose address names none, as gRPC takes it: its resolver of the proxy's name gives 443 to an address with no port
const tunnelPort = "443"

// Proxy a connection that is no HTTP request goes through to the address, read from the environment as gRPC reads it for its own
// connections (http.ProxyFromEnvironment for an https request to the address): HTTPS_PROXY or https_proxy, the hosts NO_PROXY or no_proxy
// names and this machine's own reached directly, none under CGI. ALL_PROXY not read, as gRPC reads it not. Nil for none
func TunnelProxy(env Env, address string) (*url.URL, error) {
	settings := &httpproxy.Config{HTTPSProxy: env.first("HTTPS_PROXY", "https_proxy"), NoProxy: env.first("NO_PROXY", "no_proxy"),
		CGI: env("REQUEST_METHOD") != ""}
	return settings.ProxyFunc()(&url.URL{Scheme: "https", Host: address})
}

// A connection to the address through the proxy, opened as gRPC opens one through a proxy of the environment: the proxy dialed as every
// connection of icebath is, on 443 where its address names no port, then an HTTP CONNECT to the address with the user agent given and the
// proxy's credentials as Basic authorization, an answer other than 200 refused. What the proxy sent past its answer is read first. TLS to
// the address, where the caller asks for it, is made through the tunnel by the caller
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
		conn.SetDeadline(deadline)
	}
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: address}, Header: http.Header{"User-Agent": {agent}}}
	if user := proxy.User; user != nil {
		password, _ := user.Password()
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("The proxy %s could not be asked to reach %s: %w.", proxy.Host, address, err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("The proxy %s did not answer the request to reach %s: %w.", proxy.Host, address, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("The proxy %s refused to reach %s: %s.", proxy.Host, address, response.Status)
	}
	conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &tunneled{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// A tunnel whose first bytes the proxy sent with its answer, read before the rest
type tunneled struct {
	net.Conn
	reader *bufio.Reader
}

func (t *tunneled) Read(p []byte) (int, error) {
	return t.reader.Read(p)
}
