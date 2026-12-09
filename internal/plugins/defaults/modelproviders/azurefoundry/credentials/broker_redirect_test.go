package credentials

import (
	"context"
	"net/http"
	"net/url"
	"testing"
)

// TestPublicStaysOnItsAddress checks the public client requests for a user sign-in: the OpenID configuration read, the refresh token
// grant and the authorization code grant each reach the first address with their credential, a redirect ends each request with the
// redirect error, and the server on the other origin never gets a request
func TestPublicStaysOnItsAddress(t *testing.T) {
	ctx := context.Background()
	// signedIn returns a public client for the adfs tenant at home, with a refresh token kept for the account uid-a.utid-a
	signedIn := func(env environment, home string) *public {
		return &public{env: env, client: "client-a", instance: "127.0.0.1", tenant: "adfs", tokenEndpoint: home + "/adfs/oauth2/token",
			accounts: map[string]cachedAccount{}, accessTokens: map[string]cachedToken{}, refreshTokens: map[string]cachedRefresh{
				"uid-a.utid-a|127.0.0.1|client-a": {secret: "refresh-a", homeAccount: "uid-a.utid-a", environment: "127.0.0.1", client: "client-a"}}}
	}
	for _, c := range []struct {
		name string
		// call sends the request through the public client in the environment
		call func(env environment, home string) error
		// kept reports whether the first address got the request with its credential
		kept func(hop heard) bool
	}{{
		name: "OpenID configuration",
		call: func(env environment, home string) error {
			_, err := newPublic(ctx, env, home+"/adfs", "client-a", "", false)
			return err
		},
		kept: func(hop heard) bool {
			return hop.method == http.MethodGet && hop.path == "/adfs/.well-known/openid-configuration"
		},
	}, {
		name: "refresh token",
		call: func(env environment, home string) error {
			_, err := signedIn(env, home).refresh(ctx, tokenScopes, cachedAccount{homeAccount: "uid-a.utid-a"})
			return err
		},
		kept: func(hop heard) bool {
			form, err := url.ParseQuery(hop.body)
			return err == nil && hop.method == http.MethodPost && hop.path == "/adfs/oauth2/token" &&
				form.Get("refresh_token") == "refresh-a" && hop.header.Get("X-AnchorMailbox") == "Oid:uid-a@utid-a"
		},
	}, {
		name: "authorization code",
		call: func(env environment, home string) error {
			_, err := signedIn(env, home).post(ctx, url.Values{"client_id": {"client-a"}, "grant_type": {"authorization_code"},
				"code": {"code-a"}, "code_verifier": {"verifier-a"}}, nil)
			return err
		},
		kept: func(hop heard) bool {
			form, err := url.ParseQuery(hop.body)
			return err == nil && hop.method == http.MethodPost && form.Get("code") == "code-a" && form.Get("code_verifier") == "verifier-a"
		},
	}} {
		for _, status := range redirects {
			r := newRig(t, status, true)
			err := c.call(trusting(t, r.home), r.home.URL)
			if !refused(err, status) || !hidden(err, "/adfs", "refresh-a", "code-a", "verifier-a") {
				t.Errorf("%s %d: the request ended with %v", c.name, status, err)
			}
			if hop := r.only(t, c.name); !c.kept(hop) {
				t.Errorf("%s %d: the first server took %+v", c.name, status, hop)
			}
		}
	}
}
