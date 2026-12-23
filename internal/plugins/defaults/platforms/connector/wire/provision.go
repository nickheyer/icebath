package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// ambientToken matches the body of an ambient token endpoint that is a bare token: a JWT (three or more dotted segments) or a long
// opaque bearer. Short bare words such as "unauthorized" share the alphabet but are plain-text error bodies and must fail closed.
var ambientToken = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+){2,}|[A-Za-z0-9_-]{32,})$`)
})

// ErrNoIdentity reports that no identity token URL is configured, so the link cannot ask the connector for a secret.
var ErrNoIdentity = errors.New("No identity token URL is configured, so this agent cannot request a connector secret. Set Identity token URL, or set Agent ID and Agent secret.")

// Provider is the identity provider where the link fetches the token the connector introspects to a tenant before issuing a secret.
type Provider struct {
	// Token endpoint, and the OAuth client credentials when it is one. Without either credential the URL is an ambient token endpoint
	// (a metadata-server-style address whose answer is the token, where reaching it is the credential).
	URL, Client, Secret, Scope string
}

// Token resolves the identity token. With a client ID and secret it runs the OAuth2 client_credentials grant; with neither it GETs
// the ambient endpoint, whose body is the token or a JSON envelope carrying access_token; with only one it refuses, since that is a
// mistyped grant rather than an ambient endpoint.
func (i Provider) Token(ctx context.Context, env httpx.Env) (string, error) {
	switch {
	case i.URL == "":
		return "", ErrNoIdentity
	case i.Client == "" && i.Secret == "":
		return i.ambient(ctx, env)
	case i.Client == "" || i.Secret == "":
		missing := "client secret"
		if i.Client == "" {
			missing = "client ID"
		}
		return "", fmt.Errorf("The identity token URL has a partial client credential: the %s is missing. Set both the client ID and secret "+
			"for the OAuth client credentials grant, or neither to treat the URL as an ambient token address.", missing)
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {i.Client}, "client_secret": {i.Secret}}
	if i.Scope != "" {
		form.Set("scope", i.Scope)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, i.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("The identity token URL is not a valid address: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	body, err := fetched(env, request, i.Secret)
	if err != nil {
		return "", err
	}
	var answer struct {
		Token any `json:"access_token"`
	}
	json.Unmarshal(body, &answer)
	token, _ := answer.Token.(string)
	if token = strings.TrimSpace(token); token == "" {
		return "", errors.New("The identity provider answered the client credentials grant without an access token.")
	}
	return token, nil
}

// ambient fetches the token from an ambient token endpoint.
func (i Provider) ambient(ctx context.Context, env httpx.Env) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, i.URL, nil)
	if err != nil {
		return "", fmt.Errorf("The identity token URL is not a valid address: %w", err)
	}
	request.Header.Set("Accept", "application/json, text/plain")
	body, err := fetched(env, request)
	if err != nil {
		return "", err
	}
	text, token := strings.TrimSpace(string(body)), ""
	if strings.HasPrefix(text, "{") {
		// An envelope is a deliberate token answer, so its token is not shape-checked: opaque tokens may use standard base64.
		var envelope struct {
			Token any `json:"access_token"`
		}
		if json.Unmarshal([]byte(text), &envelope) == nil {
			if found, ok := envelope.Token.(string); ok {
				token = strings.TrimSpace(found)
			}
		}
	} else if ambientToken().MatchString(text) {
		token = text
	}
	if token == "" {
		return "", errors.New("No client ID or secret is configured, so the identity token URL was read as an ambient token address, but its " +
			"answer was not a token. For the OAuth client credentials grant, set the client ID and secret too.")
	}
	return token, nil
}

// fetched runs request and returns a 2xx body, or an error describing the answer with secrets scrubbed.
func fetched(env httpx.Env, request *http.Request, secrets ...string) ([]byte, error) {
	response, err := httpx.Client(env, callWait).Do(request)
	if err != nil {
		return nil, fmt.Errorf("Could not reach the identity provider: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, fmt.Errorf("The identity provider refused the token request: %w", answered(response, secrets...))
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("Could not read the identity provider's answer: %w", err)
	}
	return body, nil
}

// Provision is what the link asserts when it asks the connector to issue a per-gateway secret for one fronted chat app. Every chat
// app is provisioned under the same gateway ID and secret: the connector keys the secret by gateway ID alone and keeps chat app and
// bot on per-app route rows, so repeated calls are idempotent on the secret and additive on routes.
type Provision struct {
	GatewayID, Platform, Bot string
	// Public inbound address of the agent and the discriminators its tenant owns; the connector writes a route row per key.
	Endpoint string
	Routes   []string
	// Stable instance ID, wake address and reply attribution name; each is left off when blank so the connector stores null.
	Instance, Wake, Display string
}

// Issued is the connector's answer to a provision call.
type Issued struct {
	GatewayID, Secret, DeliveryKey, Tenant string
	// Withheld is set when the connector answered without credentials: it holds a binding for this gateway ID that the caller could
	// prove neither ownership nor possession of, which is also the normal answer for every chat app after the first.
	Withheld bool
}

// Refused is the connector refusing a provision call with its own reason. It stays refused until something changes on the
// connector's side, so callers retry it less often than a transient failure.
type Refused struct {
	Status int
	Reason string
}

func (r *Refused) Error() string {
	return fmt.Sprintf("The connector refused to issue credentials with HTTP %d: %s", r.Status, strings.TrimSuffix(r.Reason, ".")+".")
}

// provisionBody is the /relay/provision request. The optional fields are left off when blank so the connector stores null rather
// than binding an empty string.
type provisionBody struct {
	GatewayID string   `json:"gatewayId"`
	Platform  string   `json:"platform"`
	Bot       string   `json:"botId"`
	Endpoint  string   `json:"gatewayEndpoint"`
	Routes    []string `json:"routeKeys"`
	Instance  string   `json:"instanceId,omitempty"`
	Wake      string   `json:"wakeUrl,omitempty"`
	Display   string   `json:"displayName,omitempty"`
}

// Provision posts /relay/provision with the identity token as bearer and returns what the connector issued.
func (c Connector) Provision(ctx context.Context, token string, p Provision) (Issued, error) {
	body := provisionBody{GatewayID: p.GatewayID, Platform: p.Platform, Bot: p.Bot, Endpoint: p.Endpoint, Routes: append([]string{}, p.Routes...),
		Instance: p.Instance, Wake: p.Wake, Display: p.Display}
	var answer object
	if _, err := c.post(ctx, "/relay/provision", token, body, &answer); err != nil {
		var refused *HTTPError
		if errors.As(err, &refused) {
			// Never quote the identity token, even when a hop echoes it back bare.
			if refused.Refused() {
				return Issued{}, &Refused{Status: refused.Status, Reason: refused.Reason()}
			}
			// No reason of the connector's own, or one a retry may change: name whoever answered, and the reason when there is one.
			if reason := refused.Reason(); reason != "" {
				return Issued{}, fmt.Errorf("The connector did not issue credentials: %w: %s.", err, strings.TrimSuffix(reason, "."))
			}
			return Issued{}, fmt.Errorf("The connector did not issue credentials: %w.", err)
		}
		return Issued{}, fmt.Errorf("The connector did not issue credentials: %w.", err)
	}
	if answer == nil {
		return Issued{}, errors.New("The connector answered the credentials request with something unexpected.")
	}
	issued := Issued{GatewayID: answer.text("gatewayId"), Secret: answer.text("secret"), DeliveryKey: answer.text("deliveryKey"),
		Tenant: answer.text("tenant")}
	if issued.Secret == "" {
		// The only credential-less answer the connector sends is a literal secretIssued false. No key at all, true without a secret,
		// or any other value is a malformed answer, and accepting it would mark the chat app provisioned with no credential in hand.
		if raw := strings.TrimSpace(string(answer["secretIssued"])); raw != "false" {
			return Issued{}, errors.New("The connector answered the credentials request without a secret or a reason.")
		}
		issued.Withheld = true
	}
	return issued, nil
}

// Relevance is the platform-neutral relevance policy the connector applies before delivering a message to this agent: the same
// mention gating, free-response chats and bot admission the agent applies itself, so excluded chatter never wakes it.
type Relevance struct {
	Platform string `json:"platform"`
	// A message from anyone but the owner must mention or reply to the bot, except in FreeScopes.
	RequireAddress bool     `json:"requireAddress"`
	FreeScopes     []string `json:"freeResponseScopes"`
	// Messages written by other bots are admitted.
	AllowBots bool `json:"allowOtherBots"`
}

// Policy posts a relevance policy to /relay/policy with the upgrade token as bearer, so the connector attaches it to the instance its
// stored secret record names, never one the body asserts. It returns the HTTP status, and an error only when the connector could not
// be reached.
func (c Connector) Policy(ctx context.Context, bearer string, policy Relevance) (int, error) {
	if policy.FreeScopes == nil {
		policy.FreeScopes = []string{}
	}
	status, err := c.post(ctx, "/relay/policy", bearer, policy, nil)
	var refused *HTTPError
	if err == nil || errors.As(err, &refused) {
		return status, nil
	}
	return 0, err
}
