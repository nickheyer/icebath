package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// early is the refresh window before token expiration.
	early = 5 * time.Minute
	// failedFor is how long a token or metadata lookup failure is cached before retrying.
	failedFor = time.Minute
)

// source loads Google credentials for Vertex AI from a configured service account key or Application Default Credentials.
// Credential reads stay local without network or subprocess calls. Metadata and project lookups happen lazily during renewal.
type source struct {
	mu sync.Mutex
	// Cached Google credentials keyed by profile, credential path, and content digest.
	loaded map[string]*google
	// Recent token or metadata lookup failures keyed by credential cache key.
	failed map[string]failure
	// Cached SHA-256 digests of credential files by path.
	sums credentials.Files[fileSum]
}

// fileSum stores a credential file's content digest or read error.
type fileSum struct {
	sum string
	err error
}

// readFile reads a credential file and returns a descriptive error on failure.
func readFile(from string) ([]byte, error) {
	raw, err := os.ReadFile(from)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("File %s was not found.", from)
	case err != nil:
		return nil, fmt.Errorf("File %s could not be read: %s", from, strs.Sentence(err.Error()))
	}
	return raw, nil
}

// digest returns a short hex SHA-256 prefix for raw credential bytes.
func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// prune removes expired entries from s.failed. Caller must hold s.mu.
func (s *source) prune() {
	for key, last := range s.failed {
		if time.Since(last.at) >= failedFor {
			delete(s.failed, key)
		}
	}
}

type failure struct {
	at  time.Time
	err error
}

func Register(registry *credentials.Registry) {
	registry.Register(&source{loaded: map[string]*google{}, failed: map[string]failure{}})
}

// path returns the service account key file path and its source env var, or empty strings for Application Default Credentials.
func path(account credentials.Account) (string, string) {
	if p := strings.TrimSpace(account.Fields.GetString(vertexconfig.CredentialsPath)); p != "" && account.Name != "" && fsx.Exists(p) {
		return p, ""
	}
	for _, name := range []string{vertexconfig.CredentialsPathEnv, "GOOGLE_APPLICATION_CREDENTIALS"} {
		if p, _ := account.Fields.LookupEnv(name); strings.TrimSpace(p) != "" && fsx.Exists(p) && !account.Ignores(name) {
			return p, name
		}
	}
	return "", ""
}

// environ builds an environment view for Google credential loading, excluding ignored variables.
func environ(account credentials.Account) environment {
	return environment{lookup: func(name string) (string, bool) {
		if account.Ignores(name) {
			return "", false
		}
		return account.Fields.LookupEnv(name)
	}, all: account.Fields.Environ}
}

// credentials loads or returns cached Google credentials for the account and keyPath, along with the cache key.
func (s *source) credentials(account credentials.Account, keyPath string) (*google, string, error) {
	e := environ(account)
	from := keyPath
	if from == "" {
		from = adcPath(e)
	}
	scope := account.Fields.Profile() + "|" + from + "#"
	key, raw := scope, []byte(nil)
	if from != "" {
		// Recompute the digest only when the file changes.
		read := s.sums.Read(from, func() fileSum {
			raw, err := readFile(from)
			if err != nil {
				return fileSum{err: err}
			}
			return fileSum{sum: digest(raw)}
		})
		if read.err != nil {
			return nil, key, read.err
		}
		key += read.sum
	}
	s.mu.Lock()
	cached, ok := s.loaded[key]
	last, failedBefore := s.failed[key]
	s.mu.Unlock()
	if ok {
		return cached, key, nil
	}
	if failedBefore && time.Since(last.at) < failedFor {
		return nil, key, last.err
	}
	if from != "" {
		var err error
		if raw, err = readFile(from); err != nil {
			return nil, scope, err
		}
		key = scope + digest(raw)
	}
	var g *google
	var project string
	var err error
	if keyPath != "" {
		g, project, err = fromFile(e, keyPath, raw, []string{cloudPlatform})
	} else {
		g, project, err = adc(e, from, raw, []string{cloudPlatform})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.prune()
		s.failed[key] = failure{at: time.Now(), err: err}
		return nil, key, err
	}
	g.project = cmp.Or(g.project, project)
	for other := range s.loaded {
		if strings.HasPrefix(other, scope) {
			delete(s.loaded, other)
		}
	}
	s.loaded[key] = g
	delete(s.failed, key)
	return g, key, nil
}

// failing returns the cached failure for key if it has not expired.
func (s *source) failing(key string) (failure, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.failed[key]
	return last, ok && time.Since(last.at) < failedFor
}

// remember caches an error for key, or clears the cached failure when err is nil.
func (s *source) remember(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failed, key)
		return
	}
	s.prune()
	s.failed[key] = failure{at: time.Now(), err: err}
}

// leftOut formats the error message when an external ADC sign-in source is ignored.
const leftOut = "%s ignores the Google sign-in from %s. Re-enable it in /providers, or add a service account key."

// ignored reports whether the account ignores the discovered external ADC sign-in source.
func ignored(account credentials.Account, keyPath string, g *google) bool {
	return keyPath == "" && account.Ignores(g.title)
}

// target resolves the Google Cloud project ID and region for the account.
func target(account credentials.Account, project string) (string, string) {
	own := ""
	if account.Name != "" {
		own = strings.TrimSpace(account.Fields.GetString(vertexconfig.Project))
	}
	return cmp.Or(own, strings.TrimSpace(account.Provider.Settings.GetString(vertexconfig.Project)), project),
		strings.TrimSpace(account.Provider.Settings.GetString(vertexconfig.Region))
}

// BaseURL returns the OpenAI-compatible Vertex AI base URL for the given project and region.
func BaseURL(project, region string) string {
	host := region + "-aiplatform.googleapis.com"
	switch region {
	case "global":
		host = "aiplatform.googleapis.com"
	case "us", "eu":
		host = "aiplatform." + region + ".rep.googleapis.com"
	}
	return fmt.Sprintf("https://%s/v1beta1/projects/%s/locations/%s/endpoints/openapi", host, project, region)
}

// Credential returns the cached credential and API base URL for the account without triggering network or CLI calls.
// If no valid token is cached, it attaches a signer that mints one on demand when a request runs.
func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != vertexconfig.Name || account.Name == "" {
		return credentials.Credential{}, false
	}
	keyPath, variable := path(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil {
		log.Debug().Err(err).Msg("Vertex AI credentials could not be loaded")
		return credentials.Credential{}, false
	}
	if ignored(account, keyPath, g) {
		return credentials.Credential{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, region := target(account, g.project)
	if project == "" || g.absent || g.pending(project) {
		return credentials.Credential{}, false
	}
	credential := credentials.Credential{APIKey: g.token, BaseURL: BaseURL(project, region), Auth: provider.AuthGCPOAuth, Expires: g.expiry}
	if g.token == "" || g.expired() {
		credential.APIKey, credential.Sign = "", s.signer(g, key)
	}
	switch {
	case variable != "":
		credential.Origin, credential.Source = credentials.Environment, variable
	case keyPath != "":
		credential.Origin = credentials.Saved
	case g.title == "GOOGLE_APPLICATION_CREDENTIALS":
		credential.Origin, credential.Source = credentials.Environment, g.title
	default:
		credential.Origin, credential.Source = credentials.External, g.title
	}
	return credential, true
}

// signer returns a request signing callback that refreshes expired or missing tokens before setting headers.
func (s *source) signer(g *google, key string) func(request *http.Request, body []byte) error {
	return func(request *http.Request, _ []byte) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.token == "" || g.expired() {
			if err := s.mint(request.Context(), g, key); err != nil {
				return err
			}
		}
		request.Header.Set("Authorization", "Bearer "+g.token)
		if g.quota != "" {
			request.Header.Set("x-goog-user-project", g.quota)
		}
		return nil
	}
}

// mint refreshes the Google access token and caches any failure for failedFor. Caller must hold g.mu.
func (s *source) mint(ctx context.Context, g *google, key string) error {
	if last, failed := s.failing(key); failed {
		return last.err
	}
	if err := g.refresh(ctx); err != nil {
		log.Error().Err(err).Msg("Failed to resolve Vertex AI credentials")
		s.remember(key, err)
		return err
	}
	s.remember(key, nil)
	return nil
}

// find performs one-time Compute Engine detection and project lookup before token refresh. Caller must hold g.mu.
func (s *source) find(ctx context.Context, g *google, key, project string) error {
	if g.probe != nil && !g.probed {
		g.probed, g.absent = true, !g.probe(ctx)
	}
	if g.absent || project != "" || g.lookup == nil || g.looked {
		return nil
	}
	found, err := g.lookup(ctx)
	if err != nil {
		err = fmt.Errorf("Could not find the Google Cloud project for these credentials: %w", err)
		s.remember(key, err)
		return err
	}
	g.project, g.looked = cmp.Or(found, g.project), true
	return nil
}

// Due reports whether the account needs a metadata lookup or token refresh before the next request.
func (s *source) Due(account credentials.Account) bool {
	if account.Spec() != vertexconfig.Name || account.Name == "" {
		return false
	}
	keyPath, _ := path(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil || ignored(account, keyPath, g) {
		return false
	}
	if _, failed := s.failing(key); failed {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, _ := target(account, g.project)
	if g.absent {
		return false
	}
	return g.pending(project) || g.token == "" || !g.expiry.IsZero() && time.Until(g.expiry) < early
}

// Renew resolves pending metadata or project lookups and mints a fresh access token.
func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != vertexconfig.Name {
		return false, nil
	}
	keyPath, _ := path(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil {
		return true, err
	}
	if ignored(account, keyPath, g) {
		return true, fmt.Errorf(leftOut, account.Provider.Label(), g.title)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s.remember(key, nil)
	project, _ := target(account, g.project)
	kept := g.token
	if err := s.find(ctx, g, key, project); err != nil {
		return true, err
	}
	switch {
	case g.absent:
		return true, errors.New(missingADC)
	case g.token != kept && !g.expired():
		// Project lookup for an external account already minted a valid token.
		return true, nil
	}
	return true, s.mint(ctx, g, key)
}

// serviceKey represents the fields validated in a Google service account JSON key file.
type serviceKey struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	ProjectID   string `json:"project_id"`
}

// ServiceAccount defines the sign-in flow using a Google service account JSON key file.
var ServiceAccount = credentials.SignIn{Spec: vertexconfig.Name, Title: "Google service account key", Type: credentials.APIKey, Run: serviceAccountKey}

func serviceAccountKey(p *credentials.Prompter) (credentials.Signed, error) {
	keyPath := p.Option("key")
	if keyPath == "" {
		typed, ok := p.Ask("Service account JSON key file path: ", false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		keyPath = strings.TrimSpace(typed)
	}
	if keyPath == "" {
		return credentials.Signed{}, errors.New("No key file path was provided.")
	}
	// Resolve and validate the key file path (supports ~ expansion).
	located, err := vertexconfig.KeyFile.Located(keyPath)
	if err != nil {
		return credentials.Signed{}, err
	}
	keyPath = located.(string)
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("Failed to read key file %s: %v.", keyPath, err)
	}
	var key serviceKey
	if json.Unmarshal(raw, &key) != nil || key.Type != "service_account" || key.ClientEmail == "" || key.PrivateKey == "" {
		return credentials.Signed{}, fmt.Errorf("%s is not a valid Google service account key (expected \"type\": \"service_account\", "+
			"client_email, and private_key). Create a key in the Google Cloud console under IAM & Admin > Service accounts > Keys.", keyPath)
	}
	p.Say("✓ Saved service account %s (project %s).", key.ClientEmail, key.ProjectID)
	return credentials.Signed{Fields: map[string]any{vertexconfig.CredentialsPath: keyPath}, Identity: key.ClientEmail}, nil
}

// Why returns a user-facing explanation when Vertex credentials are unavailable or incomplete.
func (s *source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != vertexconfig.Name {
		return "", false
	}
	if account.Name == "" {
		return "Connect Vertex AI in /providers with a Google service account key or account.", true
	}
	keyPath, _ := path(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil {
		return fmt.Sprintf("No Google credentials are available: %s Run `gcloud auth application-default login`, set GOOGLE_APPLICATION_CREDENTIALS, "+
			"or add a service account key in /providers.", strs.Sentence(err.Error())), true
	}
	if ignored(account, keyPath, g) {
		return fmt.Sprintf(leftOut, account.Provider.Label(), g.title), true
	}
	if last, failed := s.failing(key); failed {
		return "Vertex AI could not authenticate with Google: " + strs.Sentence(last.err.Error()), true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, _ := target(account, g.project)
	switch {
	case g.absent:
		return missingADC + " Or add a service account key in /providers.", true
	case g.probe != nil && !g.probed:
		return "No local Google credentials were found; the first request will check for Compute Engine metadata. Run `gcloud " +
			"auth application-default login`, set GOOGLE_APPLICATION_CREDENTIALS, or add a service account key in /providers.", true
	case g.pending(project):
		return "The Google Cloud project will be resolved on the first request. Set Project in /providers to configure it now.", true
	case project == "":
		return fmt.Sprintf("No Google Cloud project is configured for Vertex AI. Set Project in /providers, set %s, or use credentials that "+
			"include a project.", vertexconfig.ProjectEnv), true
	}
	return "", false
}
