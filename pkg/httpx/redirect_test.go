package httpx

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// firstAddress is where every synthetic chain starts: user info, a credential query parameter, a short credential flag and a plain
// query parameter
const firstAddress = "https://user-a:pass-a@api.example.test/start?key=secret-a&auth=on&q=words"

// given lists the headers that every synthetic request sets: credentials, a vendor header, a header key that is not canonical, an
// explicit Referer with a token in its query, and headers that describe the request
var given = http.Header{"Authorization": {"Bearer token-a"}, "Cookie": {"sid=cookie-a"}, "Proxy-Authorization": {"Basic proxy-a"},
	"X-Api-Key": {"key-a"}, "X-Vendor": {"vendor-a"}, "x-raw-secret": {"raw-a"}, "Referer": {"https://app.example.test/page?token=ref-a"},
	"Accept": {"application/json"}, "Accept-Language": {"en"}, "Range": {"bytes=0-9"}, "User-Agent": {"agent-a"}}

// staying lists the given headers that only the origin gets, and travelling lists the given headers that every hop keeps
var (
	staying    = []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key", "X-Vendor", "x-raw-secret", "Referer"}
	travelling = []string{"Accept", "Accept-Language", "Range", "User-Agent"}
)

// sent is one request that a test client sent: the method, the full address with the user info, the headers and the body
type sent struct {
	method  string
	address *url.URL
	header  http.Header
	body    string
}

// leg is the redirect that a relay answers for one address: the status and the Location header
type leg struct {
	status int
	to     string
}

// relay is the test client transport. It records each request with the full synthetic address, then asks a loopback server for the
// answer: the redirect in legs for that address, otherwise 200
type relay struct {
	server *httptest.Server
	mu     sync.Mutex
	legs   map[string]leg
	sent   []sent
}

// newRelay starts a relay and its loopback server. The server answers a request that has a to parameter with a redirect to that address
// and the status from the status parameter, and answers every other request with 200
func newRelay(t *testing.T) *relay {
	t.Helper()
	r := &relay{legs: map[string]leg{}}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		if to := req.URL.Query().Get("to"); to != "" {
			status, err := strconv.Atoi(req.URL.Query().Get("status"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Location", to)
			w.WriteHeader(status)
			return
		}
		io.WriteString(w, "{}")
	}))
	t.Cleanup(r.server.Close)
	return r
}

// spot returns the key that legs has for an address: the scheme, the host and the path
func spot(address *url.URL) string {
	return address.Scheme + "://" + address.Host + address.Path
}

// bounce sets the redirect that the relay answers for the address: the status and the Location
func (r *relay) bounce(t *testing.T, from string, status int, to string) {
	t.Helper()
	address, err := url.Parse(from)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.legs[spot(address)] = leg{status: status, to: to}
}

// take returns the requests that the relay recorded and forgets them
func (r *relay) take() []sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.sent
	r.sent = nil
	return taken
}

// client returns a test client on the relay that follows redirects with the check
func (r *relay) client(check func(*http.Request, []*http.Request) error) *http.Client {
	return &http.Client{Transport: r, CheckRedirect: check, Timeout: 10 * time.Second}
}

// RoundTrip records the request and sends it to the loopback server, which answers with the redirect in legs for the request address
func (r *relay) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		read, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = read
	}
	address := *req.URL
	r.mu.Lock()
	r.sent = append(r.sent, sent{method: req.Method, address: &address, header: req.Header.Clone(), body: string(body)})
	next, ok := r.legs[spot(req.URL)]
	r.mu.Unlock()
	target := r.server.URL + "/"
	if ok {
		target += "?" + url.Values{"status": {strconv.Itoa(next.status)}, "to": {next.to}}.Encode()
	}
	out, err := http.NewRequestWithContext(req.Context(), req.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := r.server.Client().Transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

// fetch sends a request with the given headers through the client and closes the answer body. A body that is not empty goes with the
// request
func fetch(t *testing.T, client *http.Client, method, address, body string) (*http.Response, error) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, address, reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range given {
		req.Header[name] = slices.Clone(values)
	}
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	return resp, err
}

// kept returns the first name in names that the hop lost or changed from the given headers, and an empty string when the hop has every
// name in names unchanged
func kept(hop sent, names []string) string {
	for _, name := range names {
		if !slices.Equal(hop.header[name], given[name]) {
			return name
		}
	}
	return ""
}

// leaked returns the first name in names that the hop sent, and an empty string when every name in names is absent
func leaked(hop sent, names []string) string {
	for _, name := range names {
		if len(hop.header[name]) > 0 {
			return name
		}
	}
	return ""
}

// TestRedirectKeepsEverythingOnTheOrigin checks that the first address gets the credential headers and the Referer, and that a redirect
// on the same origin keeps every header, the query and the user info. An explicit default port and a host in another case count as the
// same origin
func TestRedirectKeepsEverythingOnTheOrigin(t *testing.T) {
	for _, to := range []string{"/next?key=secret-a&q=words", "https://api.example.test:443/next?key=secret-a&q=words",
		"https://API.Example.TEST/next?key=secret-a&q=words"} {
		r := newRelay(t)
		r.bounce(t, firstAddress, http.StatusFound, to)
		if _, err := fetch(t, r.client(Redirect), http.MethodGet, firstAddress, ""); err != nil {
			t.Fatalf("%s: %v", to, err)
		}
		hops := r.take()
		if len(hops) != 2 {
			t.Fatalf("%s: the relay took %d requests", to, len(hops))
		}
		for i, hop := range hops {
			if name := kept(hop, append(slices.Clone(staying), travelling...)); name != "" {
				t.Errorf("%s: request %d sent %s = %q", to, i, name, hop.header[name])
			}
			if query := hop.address.Query(); query.Get("key") != "secret-a" || query.Get("q") != "words" {
				t.Errorf("%s: request %d went to %s", to, i, hop.address)
			}
		}
		// A relative Location resolves against the first address, so the user info comes along on the same origin
		if strings.HasPrefix(to, "/") && hops[1].address.User.String() != "user-a:pass-a" {
			t.Errorf("%s: the redirect on the origin went to %s", to, hops[1].address)
		}
	}
}

// TestRedirectDropsCredentialsOffTheOrigin checks that a change of scheme, host or port drops every header that is not portable, the
// Referer, the repeated user info and each repeated credential query parameter, and keeps the portable headers and every other query
// pair in place
func TestRedirectDropsCredentialsOffTheOrigin(t *testing.T) {
	const query = "?key=secret-a&api_key=secret-a&mirror=secret-a&auth=on&page=on&q=words&sig=sig-b"
	for change, to := range map[string]string{
		"scheme":             "http://user-a:pass-a@api.example.test/next",
		"scheme on one port": "http://user-a:pass-a@api.example.test:443/next",
		"host":               "https://user-a:pass-a@other.example.test/next",
		"subdomain":          "https://user-a:pass-a@eu.api.example.test/next",
		"port":               "https://user-a:pass-a@api.example.test:8443/next",
	} {
		r := newRelay(t)
		r.bounce(t, firstAddress, http.StatusFound, to+query)
		if _, err := fetch(t, r.client(Redirect), http.MethodGet, firstAddress, ""); err != nil {
			t.Fatalf("%s: %v", change, err)
		}
		hops := r.take()
		if len(hops) != 2 {
			t.Fatalf("%s: the relay took %d requests", change, len(hops))
		}
		if name := kept(hops[0], staying); name != "" {
			t.Errorf("%s: the first address got %s = %q", change, name, hops[0].header[name])
		}
		next := hops[1]
		if name := leaked(next, staying); name != "" {
			t.Errorf("%s: the redirect sent %s = %q", change, name, next.header[name])
		}
		if name := kept(next, travelling); name != "" {
			t.Errorf("%s: the redirect lost the portable header %s", change, name)
		}
		if next.address.User != nil || next.address.RawQuery != "page=on&q=words&sig=sig-b" {
			t.Errorf("%s: the redirect went to %s", change, next.address)
		}
	}
}

// TestRedirectKeepsTheTargetUserInfo checks that a redirect off the origin keeps user info that the target sets for itself, and drops
// user info that repeats the first user name or password
func TestRedirectKeepsTheTargetUserInfo(t *testing.T) {
	for to, want := range map[string]string{
		"https://guest@other.example.test/next":          "guest",
		"https://guest:other-b@other.example.test/next":  "guest:other-b",
		"https://guest:pass-a@other.example.test/next":   "",
		"https://user-a@other.example.test/next":         "",
		"https://user-a:other-b@other.example.test/next": "",
	} {
		r := newRelay(t)
		r.bounce(t, firstAddress, http.StatusFound, to)
		if _, err := fetch(t, r.client(Redirect), http.MethodGet, firstAddress, ""); err != nil {
			t.Fatalf("%s: %v", to, err)
		}
		hops := r.take()
		if len(hops) != 2 {
			t.Fatalf("%s: the relay took %d requests", to, len(hops))
		}
		if got := hops[1].address.User.String(); got != want {
			t.Errorf("%s: the redirect went with the user info %q, want %q", to, got, want)
		}
	}
}

// TestRedirectNeverBringsCredentialsBack checks that a chain that leaves the origin and comes back has no credential on the return or
// on any later hop
func TestRedirectNeverBringsCredentialsBack(t *testing.T) {
	r := newRelay(t)
	r.bounce(t, firstAddress, http.StatusFound, "https://other.example.test/bounce")
	r.bounce(t, "https://other.example.test/bounce", http.StatusFound, "https://user-a:pass-a@api.example.test/back?key=secret-a&q=words")
	r.bounce(t, "https://api.example.test/back", http.StatusFound, "/again?key=secret-a&q=words")
	if _, err := fetch(t, r.client(Redirect), http.MethodGet, firstAddress, ""); err != nil {
		t.Fatal(err)
	}
	hops := r.take()
	if len(hops) != 4 || hops[2].address.Path != "/back" || hops[3].address.Path != "/again" {
		t.Fatalf("the relay took %+v", hops)
	}
	for i, hop := range hops[1:] {
		if name := leaked(hop, staying); name != "" {
			t.Errorf("request %d sent %s = %q", i+1, name, hop.header[name])
		}
		if name := kept(hop, travelling); name != "" {
			t.Errorf("request %d lost the portable header %s", i+1, name)
		}
		if hop.address.User != nil || hop.address.Query().Has("key") {
			t.Errorf("request %d went to %s", i+1, hop.address)
		}
	}
}

// TestRedirectStopsTheBodyOffTheOrigin checks that a 307 or 308 sends the body again on the origin, that the same redirect off the origin
// stops with the redirect as the answer, and that a 302 or 303 off the origin drops the body and continues without credentials
func TestRedirectStopsTheBodyOffTheOrigin(t *testing.T) {
	const form = "client_secret=secret-a"
	for _, c := range []struct {
		status          int
		to              string
		resent, stopped bool
	}{
		{http.StatusTemporaryRedirect, "/kept", true, false},
		{http.StatusPermanentRedirect, "/kept", true, false},
		{http.StatusTemporaryRedirect, "https://other.example.test/posted", false, true},
		{http.StatusPermanentRedirect, "https://api.example.test:8443/posted", false, true},
		{http.StatusSeeOther, "https://other.example.test/fetched", false, false},
		{http.StatusFound, "https://other.example.test/fetched", false, false},
	} {
		r := newRelay(t)
		r.bounce(t, firstAddress, c.status, c.to)
		resp, err := fetch(t, r.client(Redirect), http.MethodPost, firstAddress, form)
		if err != nil {
			t.Fatalf("%d to %s: %v", c.status, c.to, err)
		}
		hops := r.take()
		switch {
		case c.stopped:
			if resp.StatusCode != c.status || len(hops) != 1 {
				t.Errorf("%d to %s: the client answered %d after %d requests", c.status, c.to, resp.StatusCode, len(hops))
			}
		case len(hops) != 2 || resp.StatusCode != http.StatusOK || hops[0].body != form:
			t.Errorf("%d to %s: the client answered %d after %+v", c.status, c.to, resp.StatusCode, hops)
		case c.resent && (hops[1].method != http.MethodPost || hops[1].body != form || kept(hops[1], staying) != ""):
			t.Errorf("%d to %s: the origin got %s %q with %v", c.status, c.to, hops[1].method, hops[1].body, hops[1].header)
		case !c.resent && (hops[1].method != http.MethodGet || hops[1].body != "" || leaked(hops[1], staying) != ""):
			t.Errorf("%d to %s: the other origin got %s %q with %v", c.status, c.to, hops[1].method, hops[1].body, hops[1].header)
		}
	}
}

// TestRedirectStopsAtTheTenthRedirect checks that a chain of 9 redirects on the origin completes with every credential, and that the
// tenth redirect fails after 10 requests
func TestRedirectStopsAtTheTenthRedirect(t *testing.T) {
	for _, count := range []int{9, 10, 11} {
		r := newRelay(t)
		for i := range count {
			r.bounce(t, "https://api.example.test/hop"+strconv.Itoa(i), http.StatusFound, "/hop"+strconv.Itoa(i+1))
		}
		resp, err := fetch(t, r.client(Redirect), http.MethodGet, "https://api.example.test/hop0", "")
		hops := r.take()
		switch {
		case len(hops) != 10:
			t.Errorf("%d redirects: the relay took %d requests", count, len(hops))
		case count == 9 && (err != nil || resp.StatusCode != http.StatusOK || kept(hops[9], staying) != ""):
			t.Errorf("%d redirects: the chain ended with %v and %v", count, err, hops[9].header)
		case count > 9 && !errors.Is(err, errRedirects):
			t.Errorf("%d redirects: the chain ended with %v", count, err)
		}
	}
}

// TestRedirectingKeepsTheChosenHeaders checks that Redirecting keeps the headers that keep accepts off the origin, but never the
// credentials or the Referer, and that a nil keep keeps the Portable headers
func TestRedirectingKeepsTheChosenHeaders(t *testing.T) {
	asked := map[string]bool{}
	keep := func(name string) bool {
		asked[name] = true
		return name == "X-Vendor" || name == "Authorization" || name == "Referer"
	}
	for _, c := range []struct {
		check        func(*http.Request, []*http.Request) error
		keeps, drops []string
	}{
		{Redirecting(keep), []string{"X-Vendor"}, []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key", "x-raw-secret",
			"Referer", "Accept", "Range"}},
		{Redirecting(nil), travelling, staying},
	} {
		r := newRelay(t)
		r.bounce(t, firstAddress, http.StatusFound, "https://user-a:pass-a@other.example.test/next?key=secret-a&q=words")
		if _, err := fetch(t, r.client(c.check), http.MethodGet, firstAddress, ""); err != nil {
			t.Fatal(err)
		}
		hops := r.take()
		if len(hops) != 2 {
			t.Fatalf("the relay took %d requests", len(hops))
		}
		next := hops[1]
		if name := kept(next, c.keeps); name != "" {
			t.Errorf("the redirect lost %s", name)
		}
		if name := leaked(next, c.drops); name != "" {
			t.Errorf("the redirect sent %s = %q", name, next.header[name])
		}
		if next.address.User != nil || next.address.RawQuery != "q=words" {
			t.Errorf("the redirect went to %s", next.address)
		}
	}
	if !asked["x-raw-secret"] {
		t.Errorf("keep got the names %v, without the header key that is not canonical", asked)
	}
}

// TestSecret checks which query parameter names count as credential names
func TestSecret(t *testing.T) {
	for name, want := range map[string]bool{
		"apikey": true, "api_key": true, "apiKey": true, "api-key": true, "APIKey": true, "key": true, "access_token": true,
		"accessToken": true, "accesstoken": true, "token": true, "auth": true, "client_secret": true, "clientsecret": true,
		"password": true, "passwd": true, "X-Amz-Security-Token": true, "X-Amz-Credential": true, "X-Amz-Signature": true,
		"X-Goog-Signature": true, "sig": true, "signature": true, "oauth2token": true, "session": true, "session_id": true,
		"PHPSESSID": true, "jsessionid": true, "code": true, "Code": true, "jwt": true, "pat": true,
		"q": false, "format": false, "pageno": false, "count": false, "url": false, "device_id": false, "symbol": false,
		"market": false, "monkey": false, "hotkey": false, "author": false, "path": false, "bypass": false, "keyword": false,
		"tokenizer": false, "country_code": false, "zip_code": false, "codes": false, "": false,
	} {
		if got := secret(name); got != want {
			t.Errorf("secret(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestWords checks where a parameter name splits into words
func TestWords(t *testing.T) {
	for name, want := range map[string][]string{
		"X-Amz-Security-Token": {"X", "AMZ", "SECURITY", "TOKEN"},
		"apiKey2":              {"API", "KEY", "2"},
		"APIKey":               {"APIKEY"},
		"__a..b__":             {"A", "B"},
		"oauth2token":          {"OAUTH", "2", "TOKEN"},
		"":                     nil,
	} {
		if got := words(name); !slices.Equal(got, want) {
			t.Errorf("words(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestClientsCarryTheRule checks Client and PlainClient with real transports on two loopback servers. Go's default policy keeps the
// Authorization header across a change of port on one host and keeps every other header, and both clients drop them. A client with its
// own CheckRedirect set afterwards keeps that check
func TestClientsCarryTheRule(t *testing.T) {
	none := Env(func(string) string { return "" })
	var mu sync.Mutex
	var heard []sent
	var other *httptest.Server
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		heard = append(heard, sent{method: r.Method, address: &url.URL{Host: r.Host, Path: r.URL.Path, RawQuery: r.URL.RawQuery},
			header: r.Header.Clone()})
		mu.Unlock()
		if r.URL.Path == "/start" {
			w.Header().Set("Location", other.URL+"/next?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusFound)
		}
	})
	// The other server starts first, so its address is set before the home server can answer a request
	other = httptest.NewServer(handler)
	t.Cleanup(other.Close)
	home := httptest.NewServer(handler)
	t.Cleanup(home.Close)
	take := func() []sent {
		mu.Lock()
		defer mu.Unlock()
		taken := heard
		heard = nil
		return taken
	}
	secrets := map[string]string{"Authorization": "Bearer token-a", "X-Api-Key": "key-a", "Cookie": "sid=cookie-a", "X-Vendor": "vendor-a",
		"Referer": "https://app.example.test/page?token=ref-a"}
	describing := map[string]string{"Accept": "application/json", "User-Agent": "agent-a"}
	get := func(client *http.Client) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, home.URL+"/start?key=secret-a&q=words", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, headers := range []map[string]string{secrets, describing} {
			for name, value := range headers {
				req.Header.Set(name, value)
			}
		}
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		return resp, err
	}
	clients := map[string]*http.Client{"Client": Client(none, 10*time.Second), "PlainClient": PlainClient(none, 10*time.Second)}
	for name, client := range clients {
		if _, err := get(client); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		hops := take()
		if len(hops) != 2 || hops[1].address.Host != strings.TrimPrefix(other.URL, "http://") {
			t.Fatalf("%s: the servers took %+v", name, hops)
		}
		for header, value := range secrets {
			if got := hops[0].header.Get(header); got != value {
				t.Errorf("%s: the first server got %s = %q, want %q", name, header, got, value)
			}
			if got := hops[1].header.Get(header); got != "" {
				t.Errorf("%s: the server on the other port got %s = %q", name, header, got)
			}
		}
		for header, value := range describing {
			if got := hops[1].header.Get(header); got != value {
				t.Errorf("%s: the server on the other port got %s = %q, want %q", name, header, got, value)
			}
		}
		if hops[1].address.RawQuery != "q=words" {
			t.Errorf("%s: the server on the other port got the query %q", name, hops[1].address.RawQuery)
		}
	}
	client := Client(none, 10*time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := get(client)
	if err != nil {
		t.Fatal(err)
	}
	if hops := take(); resp.StatusCode != http.StatusFound || len(hops) != 1 {
		t.Errorf("a client with its own check answered %d after %d requests", resp.StatusCode, len(hops))
	}
}
