package icebath

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	googleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
)

// signInHost is the host of the sign-in service the vendor plays: OpenRouter's, whose sign-in sends the browser back to a loopback
// address with a code, which it exchanges for a key at this host.
const signInHost = "openrouter.ai"

// signInVendor plays the sign-in service of a provider for the sign-in tests. It is the proxy every outbound HTTPS request of this process
// goes through: it answers the requests for signInHost itself, behind a certificate of an authority it has this process trust, and
// refuses every other host, so nothing reaches the network. It gives out a key for every code a sign-in exchanges, with an identity made
// of that code.
type signInVendor struct {
	proxy *httptest.Server
	site  *http.Server
	conns *signInConns
	mu    sync.Mutex
	// codes are the codes the sign-ins exchanged, in order
	codes []string
	// hold keeps every exchange waiting until it closes, nil while nothing waits
	hold chan struct{}
}

// signInConns is the listener of the vendor's own site, which takes the connections its proxy decrypts.
type signInConns struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *signInConns) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *signInConns) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *signInConns) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

// newSignInVendor starts the vendor for the test and points this process's HTTPS proxy and its extra certificate authorities at it, so a
// test calls it before it starts a server. Go's own certificate pool reads no variable the vendor sets. The vendor stops when the test
// ends.
func newSignInVendor(t *testing.T) *signInVendor {
	t.Helper()
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	authority := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "icebath sign-in test authority"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	authorityDER, err := x509.CreateCertificate(rand.Reader, authority, authority, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := x509.ParseCertificate(authorityDER)
	if err != nil {
		t.Fatal(err)
	}
	siteKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	site := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: signInHost}, DNSNames: []string{signInHost},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	siteDER, err := x509.CreateCertificate(rand.Reader, site, signer, &siteKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	trusted := filepath.Join(t.TempDir(), "authority.pem")
	if err := os.WriteFile(trusted, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authorityDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &signInVendor{conns: &signInConns{conns: make(chan net.Conn), done: make(chan struct{})}}
	v.site = &http.Server{Handler: http.HandlerFunc(v.serve), ReadHeaderTimeout: bound}
	go v.site.Serve(v.conns)
	secure := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{siteDER}, PrivateKey: siteKey}}, MinVersion: tls.VersionTLS12}
	v.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if r.Method != http.MethodConnect || err != nil || host != signInHost {
			http.Error(w, "The sign-in tests reach no other host.", http.StatusBadGateway)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			conn.Close()
			return
		}
		select {
		case v.conns.conns <- tls.Server(conn, secure):
		case <-v.conns.done:
			conn.Close()
		}
	}))
	t.Setenv("HTTPS_PROXY", v.proxy.URL)
	t.Setenv("REQUESTS_CA_BUNDLE", trusted)
	t.Cleanup(func() {
		v.proxy.Close()
		v.site.Close()
		v.conns.Close()
	})
	return v
}

// serve answers what a sign-in asks the vendor's site: a code exchanged for a key, with the identity made of the code, and the model
// list the key that was just made reads.
func (v *signInVendor) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/keys":
		var posted struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil || posted.Code == "" {
			http.Error(w, `{"error":"no code"}`, http.StatusBadRequest)
			return
		}
		v.mu.Lock()
		v.codes = append(v.codes, posted.Code)
		hold := v.hold
		v.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"key": "sk-or-" + posted.Code, "email": posted.Code + "@" + signInHost})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[{"id":"vendor/model-a","name":"Model A","context_length":8192}]}`)
	default:
		http.NotFound(w, r)
	}
}

// holding keeps every exchange from now on waiting until the function it returns releases them, which the end of the test does too.
func (v *signInVendor) holding(t *testing.T) func() {
	hold := make(chan struct{})
	v.mu.Lock()
	v.hold = hold
	v.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			v.mu.Lock()
			v.hold = nil
			v.mu.Unlock()
			close(hold)
		})
	}
	t.Cleanup(release)
	return release
}

// exchanged returns how many codes the sign-ins exchanged so far.
func (v *signInVendor) exchanged() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.codes)
}

// since returns the codes the sign-ins exchanged after the first from of them.
func (v *signInVendor) since(from int) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.codes[from:])
}

// signInProgram is the program a sign-in test plays: it keeps everything the sign-in gives it.
type signInProgram struct {
	mu       sync.Mutex
	said     []string
	shown    []string
	opened   []string
	asked    []SignInQuestion
	pastes   []SignInPaste
	progress []SignInProgress
	pages    []string
}

// signInKeep appends item to list under p's lock, from whichever goroutine the sign-in calls.
func signInKeep[T any](p *signInProgram, list *[]T, item T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*list = append(*list, item)
}

// options returns opts with Say, Show and Progress keeping what they get.
func (p *signInProgram) options(opts SignInOptions) SignInOptions {
	opts.Say = func(line string) { signInKeep(p, &p.said, line) }
	opts.Show = func(link, code string) { signInKeep(p, &p.shown, strings.TrimSpace(link+" "+code)) }
	opts.Progress = func(progress SignInProgress) { signInKeep(p, &p.progress, progress) }
	return opts
}

// stages returns what the sign-in told of stage, in order.
func (p *signInProgram) stages(stage SignInStage) []SignInProgress {
	p.mu.Lock()
	defer p.mu.Unlock()
	var told []SignInProgress
	for _, progress := range p.progress {
		if progress.Stage == stage {
			told = append(told, progress)
		}
	}
	return told
}

// signInBrowse is the user's browser coming back to address, which it reaches directly and never through a proxy. It returns the page the
// browser got, and fails the test, from any goroutine, when it got none.
func signInBrowse(t *testing.T, address string) string {
	direct := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: bound}
	reply, err := direct.Get(address)
	if err != nil {
		t.Errorf("the browser could not come back to %s: %v", address, err)
		return ""
	}
	defer reply.Body.Close()
	page, err := io.ReadAll(reply.Body)
	if err != nil || reply.StatusCode != http.StatusOK {
		t.Errorf("the browser coming back to %s got %d %q (%v), want a page", address, reply.StatusCode, page, err)
	}
	return string(page)
}

// signInReturnOf reads a sign-in link: the loopback address it sends the browser back to, and the state the browser brings along.
func signInReturnOf(t *testing.T, link string) (redirect, state string) {
	at, err := url.Parse(link)
	if err != nil {
		t.Errorf("the sign-in link %q cannot be read: %v", link, err)
		return "", ""
	}
	query := at.Query()
	return cmp.Or(query.Get("callback_url"), query.Get("redirect_uri")), query.Get("state")
}

// signInBack returns the address the browser comes back to at redirect with code and state, at the IPv4 loopback address, where a
// listener for a name of this computer always listens.
func signInBack(t *testing.T, redirect, code, state string) string {
	at, err := url.Parse(redirect)
	if err != nil {
		t.Errorf("the address %q to come back to cannot be read: %v", redirect, err)
		return ""
	}
	at.Host = net.JoinHostPort("127.0.0.1", at.Port())
	at.RawQuery = url.Values{"code": {code}, "state": {state}}.Encode()
	return at.String()
}

// signInDeaf fails the test when anything on this computer still listens at the port of redirect.
func signInDeaf(t *testing.T, redirect string) {
	t.Helper()
	at, err := url.Parse(redirect)
	if err != nil || at.Port() == "" {
		t.Errorf("the sign-in sent no loopback address to come back to: %q", redirect)
		return
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", at.Port()), time.Second); err == nil {
		conn.Close()
		t.Errorf("something still listens at %s once SignIn returned", redirect)
	}
}

// signInFree returns a port of this computer's IPv4 loopback address that is free now.
func signInFree(t *testing.T) string {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer free.Close()
	_, port, err := net.SplitHostPort(free.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// TestSignIn verifies the sign-in driver against a real embedded server. OpenRouter's browser sign-in, whose service the vendor plays,
// runs for a browser on the server's computer, on this client's computer and on a third one, with the browser's return caught by the
// client's listener or by the program itself, coming back twice or with another sign-in's state. A Vertex AI sign-in takes a key file the
// user picks, a sign-in stops when its context ends, a newer sign-in replaces one that asks a question, and a slash command that starts
// a sign-in on the server asks this client to open its link.
func TestSignIn(t *testing.T) {
	for _, name := range []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID",
		"STACKBLITZ"} {
		// This process counts as one with a browser of its own, whichever shell runs the tests.
		t.Setenv(name, "")
	}
	vendor := newSignInVendor(t)
	mock := newTour(t)
	t.Setenv(spotifyconfig.ClientIDEnv, "tour-client")
	t.Setenv(spotifyconfig.RedirectEnv, "http://127.0.0.1:"+signInFree(t)+"/spotify/callback")
	srv := serving(t, ServerOptions{Dir: isolated(t), Private: true})
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{Features: []string{FeatureOpen}})
	if err != nil {
		t.Fatalf("Server.Client failed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	// The mock provider gives the sessions a slash command runs in a model.
	connected := step(t, "the mock provider added and chosen")
	mock.connect(t, ctx, c)
	connected()

	t.Run("a browser on the server's computer comes back to the server", func(t *testing.T) {
		p := &signInProgram{}
		from := vendor.exchanged()
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name,
			Open: func(_ context.Context, link string) error {
				signInKeep(p, &p.opened, link)
				redirect, state := signInReturnOf(t, link)
				signInKeep(p, &p.pages, signInBrowse(t, signInBack(t, redirect, "here-1", state)))
				return nil
			},
			Paste: func(ctx context.Context, paste SignInPaste) (string, error) {
				signInKeep(p, &p.pastes, paste)
				<-ctx.Done()
				return "", nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account the browser's return saved", err)
		}
		if signed.Identity != "here-1@"+signInHost || signed.Account == nil || signed.Provider.GetSpec() != openrouterconfig.Name {
			t.Errorf("SignIn() = %+v, want the account of here-1 on an OpenRouter provider", signed)
		}
		if len(p.opened) != 1 || !strings.HasPrefix(p.opened[0], "https://"+signInHost+"/auth?") {
			t.Errorf("the links opened are %q, want the sign-in link once", p.opened)
		}
		if len(p.pages) != 1 || !strings.Contains(p.pages[0], "You are signed in to OpenRouter") {
			t.Errorf("the browser got %q, want the server's page that says it signed in", p.pages)
		}
		if listened := p.stages(SignInListening); len(listened) > 0 {
			t.Errorf("the client listened at %+v for a browser on the server's computer", listened)
		}
		if len(p.pastes) != 1 || p.pastes[0].Needed || p.pastes[0].Redirect == "" {
			t.Errorf("the pastes offered are %+v, want one offered in case the browser cannot reach the server", p.pastes)
		}
		if got := vendor.since(from); !slices.Equal(got, []string{"here-1"}) {
			t.Errorf("the codes exchanged are %q, want here-1", got)
		}
	})

	t.Run("a browser on this client's computer comes back through the client", func(t *testing.T) {
		p := &signInProgram{}
		from := vendor.exchanged()
		var redirect string
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserOnClient,
			Open: func(_ context.Context, link string) error {
				signInKeep(p, &p.opened, link)
				var state string
				redirect, state = signInReturnOf(t, link)
				signInKeep(p, &p.pages, signInBrowse(t, signInBack(t, redirect, "relay-1", state)))
				return nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account the relayed return saved", err)
		}
		if signed.Identity != "relay-1@"+signInHost || signed.Account == nil {
			t.Errorf("SignIn() = %+v, want the account of relay-1", signed)
		}
		if len(p.opened) != 1 {
			t.Errorf("the links opened are %q, want the sign-in link once", p.opened)
		}
		if listened := p.stages(SignInListening); len(listened) != 1 || listened[0].Redirect != redirect {
			t.Errorf("the client listened at %+v, want once at %s", listened, redirect)
		}
		if returned := p.stages(SignInReturned); len(returned) != 1 || !returned[0].Accepted {
			t.Errorf("the returns passed on are %+v, want one the sign-in took", returned)
		}
		if len(p.pages) != 1 || !strings.Contains(p.pages[0], "You are signed in to OpenRouter") {
			t.Errorf("the browser got %q, want the page the server gave for the relayed return", p.pages)
		}
		if got := vendor.since(from); !slices.Equal(got, []string{"relay-1"}) {
			t.Errorf("the codes exchanged are %q, want relay-1", got)
		}
		signInDeaf(t, redirect)
	})

	t.Run("a browser on a third computer gets steps to follow there", func(t *testing.T) {
		p := &signInProgram{}
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserAway,
			Open: func(_ context.Context, link string) error {
				t.Errorf("a browser on another computer had %s opened on this one", link)
				return nil
			},
			Ask: func(_ context.Context, question SignInQuestion) (string, error) {
				signInKeep(p, &p.asked, question)
				return "away-1", nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account the typed code saved", err)
		}
		if signed.Identity != "away-1@"+signInHost {
			t.Errorf("SignIn() = %+v, want the account of away-1", signed)
		}
		if !slices.Equal(p.asked, []SignInQuestion{{Text: "Code", Secret: true}}) {
			t.Errorf("the questions asked are %+v, want the secret code question alone", p.asked)
		}
		if !slices.ContainsFunc(p.shown, func(shown string) bool { return strings.HasPrefix(shown, "https://"+signInHost+"/auth?") }) {
			t.Errorf("the links shown are %q, want the sign-in link for the user to open", p.shown)
		}
		if listened := p.stages(SignInListening); len(listened) > 0 {
			t.Errorf("the client listened at %+v for a browser on another computer", listened)
		}
	})

	t.Run("a file the user picks is sent as its contents", func(t *testing.T) {
		p := &signInProgram{}
		key := filepath.Join(t.TempDir(), "vertex-key.json")
		contents := `{"type":"service_account","project_id":"tour-project","client_email":"signer@tour-project.iam.gserviceaccount.com",` +
			`"private_key":"-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----\n"}`
		if err := os.WriteFile(key, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: googleconfig.Name, Method: googleconfig.ServiceAccountType,
			File: func(_ context.Context, question SignInQuestion) (string, error) {
				signInKeep(p, &p.asked, question)
				return key, nil
			},
			Ask: func(_ context.Context, question SignInQuestion) (string, error) {
				t.Errorf("the sign-in asked %+v, want its file question answered with the file picked", question)
				return "", errors.New("This test answers no question.")
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account of the key file picked", err)
		}
		if signed.Identity != "signer@tour-project.iam.gserviceaccount.com" || signed.Account == nil {
			t.Errorf("SignIn() = %+v, want the account of the service account in the key file", signed)
		}
		if len(p.asked) != 1 || !p.asked[0].File || p.asked[0].Secret {
			t.Errorf("the files asked for are %+v, want one file question", p.asked)
		}
		for _, line := range append(slices.Clone(p.said), p.shown...) {
			if strings.Contains(line, "PRIVATE KEY") {
				t.Errorf("the sign-in showed the key file's contents: %q", line)
			}
		}
	})

	t.Run("a sign-in whose context ends is cancelled on the server", func(t *testing.T) {
		p := &signInProgram{}
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		var redirect string
		_, err := c.SignIn(stopped, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserOnClient,
			Open: func(_ context.Context, link string) error {
				redirect, _ = signInReturnOf(t, link)
				cancel()
				return nil
			}}))
		failed, ok := errors.AsType[*SignInError](err)
		if !errors.Is(err, context.Canceled) || !ok || failed.Failure != providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED {
			t.Fatalf("SignIn() = %v, want the cancel the server said it made, caused by the context", err)
		}
		if listened := p.stages(SignInListening); len(listened) != 1 {
			t.Errorf("the client listened at %+v, want once before the sign-in was cancelled", listened)
		}
		signInDeaf(t, redirect)
	})

	t.Run("a sign-in a newer one replaces ends while its question is open", func(t *testing.T) {
		keyed := SignInOptions{Spec: customconfig.Name, Method: credentials.APIKey,
			Settings: map[string]string{providerconfig.BaseURL: mock.base()}}
		asking := make(chan struct{})
		withdrawn := false
		replaced := make(chan error, 1)
		first := keyed
		first.Ask = func(ctx context.Context, _ SignInQuestion) (string, error) {
			close(asking)
			<-ctx.Done()
			withdrawn = true
			return "", ctx.Err()
		}
		go func() {
			_, err := c.SignIn(ctx, first)
			replaced <- err
		}()
		select {
		case <-asking:
		case <-ctx.Done():
			t.Fatal("the first sign-in never asked for its key")
		}
		p := &signInProgram{}
		second := p.options(keyed)
		second.Ask = func(_ context.Context, question SignInQuestion) (string, error) {
			signInKeep(p, &p.asked, question)
			return "sk-tour-key", nil
		}
		signed, err := c.SignIn(ctx, second)
		if err != nil || signed.Account == nil {
			t.Fatalf("the newer sign-in = (%+v, %v), want the key's account saved", signed, err)
		}
		if !slices.Equal(p.asked, []SignInQuestion{{Text: "API key", Secret: true}}) {
			t.Errorf("the newer sign-in asked %+v, want the secret key question", p.asked)
		}
		select {
		case err := <-replaced:
			failed, ok := errors.AsType[*SignInError](err)
			if !ok || failed.Failure != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED ||
				failed.Error() != "A newer sign-in to this provider replaced this one." || !withdrawn {
				t.Errorf("the replaced sign-in ended with %v (question withdrawn: %t), want the server's last step at once", err, withdrawn)
			}
		case <-ctx.Done():
			t.Fatal("the replaced sign-in waited for an answer to its question")
		}
	})

	t.Run("a browser return that comes twice is taken once", func(t *testing.T) {
		p := &signInProgram{}
		from := vendor.exchanged()
		release := vendor.holding(t)
		var redirect string
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserOnClient,
			Open: func(_ context.Context, link string) error {
				var state string
				redirect, state = signInReturnOf(t, link)
				for _, code := range []string{"twice-1", "twice-2"} {
					signInKeep(p, &p.pages, signInBrowse(t, signInBack(t, redirect, code, state)))
				}
				// The first return's code is exchanged only now, so the second return came while the sign-in still waited on it.
				release()
				return nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account of the first return", err)
		}
		if signed.Identity != "twice-1@"+signInHost {
			t.Errorf("SignIn() = %+v, want the account of twice-1", signed)
		}
		if got := vendor.since(from); !slices.Equal(got, []string{"twice-1"}) {
			t.Errorf("the codes exchanged are %q, want twice-1 alone", got)
		}
		if len(p.pages) != 2 || !strings.Contains(p.pages[0], "You are signed in to OpenRouter") || p.pages[1] != p.pages[0] {
			t.Errorf("the browser got %q, want the signed-in page for both returns", p.pages)
		}
		if returned := p.stages(SignInReturned); len(returned) != 1 || !returned[0].Accepted {
			t.Errorf("the returns passed on are %+v, want only the first one, taken", returned)
		}
		signInDeaf(t, redirect)
	})

	t.Run("a return with another sign-in's state is not taken", func(t *testing.T) {
		p := &signInProgram{}
		from := vendor.exchanged()
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserOnClient,
			Open: func(_ context.Context, link string) error {
				redirect, state := signInReturnOf(t, link)
				signInKeep(p, &p.pages, signInBrowse(t, signInBack(t, redirect, "stray-1", "not-"+state)))
				signInKeep(p, &p.pages, signInBrowse(t, signInBack(t, redirect, "state-1", state)))
				return nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account of the return with the sign-in's state", err)
		}
		if signed.Identity != "state-1@"+signInHost {
			t.Errorf("SignIn() = %+v, want the account of state-1", signed)
		}
		if got := vendor.since(from); !slices.Equal(got, []string{"state-1"}) {
			t.Errorf("the codes exchanged are %q, want state-1 alone", got)
		}
		if len(p.pages) != 2 || !strings.Contains(p.pages[0], "another sign-in") || strings.Contains(p.pages[0], "You are signed in") ||
			!strings.Contains(p.pages[1], "You are signed in to OpenRouter") {
			t.Errorf("the browser got %q, want the page of another sign-in, then the signed-in page", p.pages)
		}
		returned := p.stages(SignInReturned)
		if len(returned) != 2 || returned[0].Accepted || !returned[1].Accepted {
			t.Errorf("the returns passed on are %+v, want the stray one refused and the next one taken", returned)
		}
	})

	t.Run("a program catches the browser's return itself", func(t *testing.T) {
		p := &signInProgram{}
		links := make(chan string, 1)
		signed, err := c.SignIn(ctx, p.options(SignInOptions{Spec: openrouterconfig.Name, Browser: BrowserOnClient,
			Open: func(_ context.Context, link string) error {
				select {
				case links <- link:
				default:
					t.Errorf("the sign-in asked to open %s after its link", link)
				}
				return nil
			},
			Catch: func(ctx context.Context, redirect string, relay func(context.Context, string) (SignInReturn, error)) error {
				var link string
				select {
				case link = <-links:
				case <-ctx.Done():
					return nil
				}
				_, state := signInReturnOf(t, link)
				at, err := url.Parse(redirect)
				if err != nil {
					t.Errorf("the address %q to come back to cannot be read: %v", redirect, err)
					return err
				}
				took, err := relay(ctx, at.Path+"?"+url.Values{"code": {"caught-1"}, "state": {state}}.Encode())
				if err != nil || !took.Accepted || !strings.Contains(took.Page, "You are signed in to OpenRouter") {
					t.Errorf("the caught return = %+v (%v), want it taken with the signed-in page", took, err)
				}
				<-ctx.Done()
				return nil
			}}))
		if err != nil {
			t.Fatalf("SignIn() = %v, want the account of the caught return", err)
		}
		if signed.Identity != "caught-1@"+signInHost {
			t.Errorf("SignIn() = %+v, want the account of caught-1", signed)
		}
		if listened := p.stages(SignInListening); len(listened) > 0 {
			t.Errorf("the client listened at %+v while the program caught the return itself", listened)
		}
	})

	t.Run("a slash command's answer opens its link on this computer", func(t *testing.T) {
		session, _ := opened(t, ctx, c, "")
		answer, err := agentv1connect.NewAgentServiceClient(c.Conn()).Command(ctx, &agentv1.CommandRequest{SessionId: session,
			Line: "/spotify signin", Surface: KindDesktop})
		if err != nil {
			t.Fatalf("/spotify signin failed: %v", err)
		}
		var links []string
		performed, err := OpenAction(ctx, answer.GetUiAction(), func(_ context.Context, link string) error {
			links = append(links, link)
			return nil
		})
		if !performed || err != nil || len(links) != 1 || links[0] != answer.GetUiAction().GetArgument() ||
			!strings.Contains(answer.GetOutput(), links[0]) {
			t.Fatalf("OpenAction(%v) = (%v, %v) and opened %q, want the link of the answer opened once", answer.GetUiAction(), performed,
				err, links)
		}
		// The browser comes back refused, which ends the sign-in the command started on the server.
		redirect, state := signInReturnOf(t, links[0])
		at, err := url.Parse(redirect)
		if err != nil {
			t.Fatalf("the Spotify link sends the browser back to %q: %v", redirect, err)
		}
		at.RawQuery = url.Values{"error": {"access_denied"}, "state": {state}}.Encode()
		if page := signInBrowse(t, at.String()); !strings.Contains(page, "failed") {
			t.Errorf("the browser coming back refused got %q, want the page that says the sign-in failed", page)
		}
	})
}

// TestAnOpenActionOpensOnlyTheLinkTheServerSent verifies that OpenAction does nothing for an action that is not ActionOpen, opens the
// link of an ActionOpen action exactly as it came, and refuses any link that is not an absolute http or https address.
func TestAnOpenActionOpensOnlyTheLinkTheServerSent(t *testing.T) {
	ctx := timed(t)
	var links []string
	open := func(_ context.Context, link string) error {
		links = append(links, link)
		return nil
	}
	for _, action := range []*slashv1.UiAction{nil, {Kind: slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW, Target: "providers"},
		{Kind: slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, Target: "copy", Argument: "https://accounts.example.test/"}} {
		if performed, err := OpenAction(ctx, action, open); performed || err != nil {
			t.Errorf("OpenAction(%v) = (%v, %v), want nothing done", action, performed, err)
		}
	}
	link := "https://accounts.example.test/authorize?client_id=tour&state=a%20b"
	performed, err := OpenAction(ctx, &slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, Target: ActionOpen,
		Argument: link}, open)
	if !performed || err != nil || !slices.Equal(links, []string{link}) {
		t.Fatalf("OpenAction of %s = (%v, %v) and opened %q, want the link opened as it came", link, performed, err, links)
	}
	for _, unsafe := range []string{"", "file:///etc/passwd", "javascript:alert(1)", " https://accounts.example.test/", "https://",
		"accounts.example.test/authorize"} {
		performed, err := OpenAction(ctx, &slashv1.UiAction{Kind: slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION, Target: ActionOpen,
			Argument: unsafe}, open)
		if !performed || !errors.Is(err, ErrUnsafeLink) {
			t.Errorf("OpenAction of %q = (%v, %v), want it refused with ErrUnsafeLink", unsafe, performed, err)
		}
	}
	if len(links) != 1 {
		t.Errorf("the links opened are %q, want the safe one alone", links)
	}
}

// TestTheOpenActionIsTheServers verifies that the client action and the client feature a program declares are the ones the server asks
// for.
func TestTheOpenActionIsTheServers(t *testing.T) {
	if ActionOpen != slash.ActionOpen || FeatureOpen != slash.ActionFeature(slash.ActionOpen) {
		t.Errorf("the package says %q and %q where the server says %q and %q", ActionOpen, FeatureOpen, slash.ActionOpen,
			slash.ActionFeature(slash.ActionOpen))
	}
	if !slices.Contains(slash.Actions(), ActionOpen) {
		t.Errorf("the server's client actions %q leave out %q", slash.Actions(), ActionOpen)
	}
}

// TestAPickedFileIsSentWithinItsBound verifies what a sign-in sends for a file the user picked: text as it is, anything else in
// standard base64, and nothing for a file past the bound, a folder or a file that is missing.
func TestAPickedFileIsSentWithinItsBound(t *testing.T) {
	dir := t.TempDir()
	text := filepath.Join(dir, "key.json")
	if err := os.WriteFile(text, []byte(`{"key":"value"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := pickedFile(text, 64); err != nil || got != `{"key":"value"}` {
		t.Errorf("pickedFile of a text file = (%q, %v), want its text", got, err)
	}
	binary := filepath.Join(dir, "key.pfx")
	data := []byte{0x30, 0x82, 0xff, 0xfe, 0x00, 0x01}
	if err := os.WriteFile(binary, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := pickedFile(binary, 64); err != nil || got != base64.StdEncoding.EncodeToString(data) {
		t.Errorf("pickedFile of a binary file = (%q, %v), want it in standard base64", got, err)
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, []byte(strings.Repeat("a", 65)), 0o600); err != nil {
		t.Fatal(err)
	}
	refusals := map[string]string{large: "more than the 64", dir: "is not a file", filepath.Join(dir, "missing.json"): "does not exist"}
	for path, want := range refusals {
		if got, err := pickedFile(path, 64); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("pickedFile(%s) = (%q, %v), want it refused saying %q", path, got, err, want)
		}
	}
}
