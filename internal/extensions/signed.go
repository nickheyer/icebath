package extensions

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Signer attaches a provider account's credential to an extension request bound for that provider, so an extension can use the user's
// sign-in without holding the token. The credential is resolved through icebath's own renewal path.
type Signer interface {
	// Sign returns the headers that carry the profile's credential for provider and the origins (scheme://host:port) it may be sent to. It
	// returns an error telling the user to sign in when the profile has no usable credential.
	Sign(ctx context.Context, cfg *config.Config, provider string) (headers map[string]string, origins []string, err error)
}

// origin returns u's scheme, host, and port, with the scheme's default port filled in.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// signedFetch serves a Fetch that names a sign-in: an OAuth client the manifest declares, else a provider it lists under requires_auth.
// The credential goes only to that sign-in's origins, no redirect is followed, and the extension gets the response without the credential.
func (g *Guest) signedFetch(ctx context.Context, cfg *config.Config, request *protocolv1.Fetch) (*protocolv1.Response, error) {
	e := g.extension
	m := e.Manifest
	signIn := strings.TrimSpace(request.GetSignIn())
	target, err := url.Parse(request.GetUrl())
	switch {
	case err != nil || !target.IsAbs() || target.Hostname() == "":
		return nil, wire.Denied("Signed requests need an absolute URL.")
	case target.User != nil:
		return nil, wire.Denied("Refusing to send the %s sign-in to a URL with user info.", signIn)
	}
	var origins []string
	var sign func() (map[string]string, error)
	if client, ok := m.client(signIn); ok {
		for _, h := range client.Hosts {
			origins = append(origins, "https://"+h+":443")
		}
		sign = func() (map[string]string, error) {
			token, err := g.host.bearer(ctx, cfg, e, client)
			if err != nil {
				return nil, wire.Unavailable("%s", err.Error())
			}
			return map[string]string{"Authorization": "Bearer " + token}, nil
		}
	} else if slices.Contains(m.RequiresAuth, signIn) {
		signer, ok := capability[Signer](&g.host.Registry)
		if !ok {
			return nil, wire.Unavailable("This icebath build cannot send signed provider requests.")
		}
		var headers map[string]string
		headers, origins, err = signer.Sign(ctx, cfg, signIn)
		if err != nil {
			return nil, wire.Unavailable("%s", err.Error())
		}
		sign = func() (map[string]string, error) { return headers, nil }
	} else {
		return nil, wire.Denied("%s does not declare the sign-in %s. Declare it under oauth or requires_auth in its manifest and reinstall.",
			e.Title(), signIn)
	}
	if !slices.Contains(origins, origin(target)) {
		return nil, wire.Denied("Refusing to send the %s sign-in to %s, which is not one of its hosts.", signIn, target.Hostname())
	}
	headers, err := sign()
	if err != nil {
		return nil, err
	}
	timeout := httpTimeout
	if limit := request.GetTimeout().AsDuration(); limit > 0 {
		timeout = limit
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if len(request.GetBody()) > 0 {
		body = bytes.NewReader(request.GetBody())
	}
	req, err := http.NewRequestWithContext(ctx, cmp.Or(strings.ToUpper(request.GetMethod()), http.MethodGet), target.String(), body)
	if err != nil {
		return nil, err
	}
	for name, value := range request.GetHeaders() {
		req.Header.Set(name, value)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	client := web.Client(cfg, timeout, false)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		// The transport error may carry the request, so only its kind goes back.
		return nil, wire.Unavailable("The signed request to %s failed. Check the connection and try again.", target.Hostname())
	}
	return responded(resp, target)
}
