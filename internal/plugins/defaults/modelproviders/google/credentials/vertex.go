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

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// early is the refresh window before Vertex AI token expiration.
	early = 5 * time.Minute
	// failedFor is how long a token or metadata lookup failure is cached before retrying.
	failedFor = time.Minute
)

// vertexSource loads Google credentials for Vertex AI accounts from a configured service account key or Application Default Credentials.
// Credential reads stay local without network or subprocess calls. Metadata and project lookups happen lazily during renewal.
type vertexSource struct {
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
func (s *vertexSource) prune() {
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

func newVertexSource() *vertexSource {
	return &vertexSource{loaded: map[string]*google{}, failed: map[string]failure{}}
}

// vertexPath returns the service account key file path and its source env var, or empty strings for Application Default Credentials.
func vertexPath(account credentials.Account) (string, string) {
	if p := strings.TrimSpace(account.Fields.GetString(googleconfig.CredentialsPath)); p != "" && account.Name != "" && fsx.Exists(p) {
		return p, ""
	}
	for _, name := range []string{googleconfig.CredentialsPathEnv, "GOOGLE_APPLICATION_CREDENTIALS"} {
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
func (s *vertexSource) credentials(account credentials.Account, keyPath string) (*google, string, error) {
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
func (s *vertexSource) failing(key string) (failure, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.failed[key]
	return last, ok && time.Since(last.at) < failedFor
}

// remember caches an error for key, or clears the cached failure when err is nil.
func (s *vertexSource) remember(key string, err error) {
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

// vertexTarget resolves the Google Cloud project ID and region for the account.
func vertexTarget(account credentials.Account, project string) (string, string) {
	own := ""
	if account.Name != "" {
		own = strings.TrimSpace(account.Fields.GetString(googleconfig.Project))
	}
	region := cmp.Or(strings.TrimSpace(account.Provider.Settings.GetString(googleconfig.Region)), googleconfig.DefaultRegion)
	return cmp.Or(own, strings.TrimSpace(account.Provider.Settings.GetString(googleconfig.Project)), project), region
}

// VertexBaseURL returns the OpenAI-compatible Vertex AI base URL for the given project and region.
func VertexBaseURL(project, region string) string {
	region = cmp.Or(strings.TrimSpace(region), googleconfig.DefaultRegion)
	host := region + "-aiplatform.googleapis.com"
	switch region {
	case "global":
		host = "aiplatform.googleapis.com"
	case "us", "eu":
		host = "aiplatform." + region + ".rep.googleapis.com"
	}
	return fmt.Sprintf("https://%s/v1beta1/projects/%s/locations/%s/endpoints/openapi", host, project, region)
}

func (s *vertexSource) owns(account credentials.Account) bool {
	return account.Spec() == googleconfig.Name && account.Name != "" && accountKind(account) == googleconfig.TypeVertex
}

// Credential returns the cached credential and API base URL for a Vertex AI account without triggering network or CLI calls.
// If no valid token is cached, it attaches a signer that mints one on demand when a request runs.
func (s *vertexSource) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !s.owns(account) {
		return credentials.Credential{}, false
	}
	keyPath, variable := vertexPath(account)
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
	project, region := vertexTarget(account, g.project)
	if project == "" || g.absent || g.pending(project) {
		return credentials.Credential{}, false
	}
	credential := credentials.Credential{APIKey: g.token, BaseURL: VertexBaseURL(project, region), Auth: provider.AuthGCPOAuth, Expires: g.expiry}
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
func (s *vertexSource) signer(g *google, key string) func(request *http.Request, body []byte) error {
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
func (s *vertexSource) mint(ctx context.Context, g *google, key string) error {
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
func (s *vertexSource) find(ctx context.Context, g *google, key, project string) error {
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
func (s *vertexSource) Due(account credentials.Account) bool {
	if !s.owns(account) {
		return false
	}
	keyPath, _ := vertexPath(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil || ignored(account, keyPath, g) {
		return false
	}
	if _, failed := s.failing(key); failed {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, _ := vertexTarget(account, g.project)
	if g.absent {
		return false
	}
	return g.pending(project) || g.token == "" || !g.expiry.IsZero() && time.Until(g.expiry) < early
}

// Renew resolves pending metadata or project lookups and mints a fresh access token.
func (s *vertexSource) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !s.owns(account) {
		return false, nil
	}
	keyPath, _ := vertexPath(account)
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
	project, _ := vertexTarget(account, g.project)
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

// keyNeeds says what a Google service account key holds and where to make one.
const keyNeeds = "It needs \"type\": \"service_account\", client_email and private_key. Create a key in the Google Cloud console under " +
	"IAM & Admin > Service accounts > Keys."

// validKey parses raw as a Google service account key and reports whether it is one.
func validKey(raw []byte) (serviceKey, bool) {
	var key serviceKey
	if json.Unmarshal(raw, &key) != nil || key.Type != "service_account" || key.ClientEmail == "" || key.PrivateKey == "" {
		return serviceKey{}, false
	}
	return key, true
}

// VertexServiceAccount defines the sign-in flow using a Google service account JSON key for Vertex AI: the key file's contents, kept in
// the profile, or a path on the computer icebath runs on.
var VertexServiceAccount = credentials.SignIn{
	Spec:     googleconfig.Name,
	Title:    "Vertex AI service account key",
	About:    "Use a Google Cloud service account JSON key file",
	Type:     googleconfig.ServiceAccountType,
	Run:      serviceAccountKey,
	File:     true,
	Attended: true,
}

// serviceAccountKey signs in with a service account key: a "key" option or the answer to the question names the key file's path, or
// holds the key itself, which is kept as a file of the profile that the account names as it names a path.
func serviceAccountKey(p *credentials.Prompter) (credentials.Signed, error) {
	keyPath := p.Option("key")
	if keyPath == "" {
		typed, ok := p.AskFile("Service account JSON key: the file's contents, or a path on the computer icebath runs on")
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		keyPath = strings.TrimSpace(typed)
	}
	if keyPath == "" {
		return credentials.Signed{}, errors.New("No key file or path was given.")
	}
	if !strings.HasPrefix(keyPath, "{") {
		return keyFile(p, keyPath)
	}
	// A path never starts with a brace, so this is the key itself.
	if _, ok := validKey([]byte(keyPath)); !ok {
		return credentials.Signed{}, fmt.Errorf("The pasted text is not a valid Google service account key. %s", keyNeeds)
	}
	kept, err := p.KeepFile(googleconfig.Name, "json", []byte(keyPath+"\n"))
	if err != nil {
		return credentials.Signed{}, err
	}
	signed, err := keyFile(p, kept)
	if err != nil {
		// A sign-in that saved no account leaves no file behind.
		os.Remove(kept)
	}
	return signed, err
}

// keyFile signs in with the service account key file at keyPath.
func keyFile(p *credentials.Prompter, keyPath string) (credentials.Signed, error) {
	// Resolve and validate the key file path (supports ~ expansion).
	located, err := googleconfig.KeyFile.Located(keyPath)
	if err != nil {
		return credentials.Signed{}, err
	}
	keyPath = located.(string)
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("Failed to read key file %s: %s", keyPath, strs.Sentence(err.Error()))
	}
	key, ok := validKey(raw)
	if !ok {
		return credentials.Signed{}, fmt.Errorf("%s is not a valid Google service account key. %s", keyPath, keyNeeds)
	}
	p.Say("Saved service account %s, project %s.", key.ClientEmail, key.ProjectID)
	return credentials.Signed{
		Fields: map[string]any{
			googleconfig.AccountType:     googleconfig.TypeVertex,
			googleconfig.CredentialsPath: keyPath,
		},
		Identity: key.ClientEmail,
	}, nil
}

// VertexIAM connects Vertex AI using the Application Default Credentials of the computer icebath runs on (gcloud, workload identity, or
// Compute Engine).
var VertexIAM = credentials.SignIn{
	Spec:     googleconfig.Name,
	Title:    "Vertex AI / Google Cloud IAM",
	About:    "Use the Application Default Credentials or gcloud sign-in of the icebath computer",
	Type:     googleconfig.VertexIAMType,
	Run:      vertexIAM,
	Local:    true,
	Attended: true,
}

func vertexIAM(p *credentials.Prompter) (credentials.Signed, error) {
	fields := map[string]any{googleconfig.AccountType: googleconfig.TypeVertex}
	project := strings.TrimSpace(p.Option("project"))
	if project == "" {
		project = signInString(p.Settings, googleconfig.Project)
	}
	if project == "" && p.Env != nil {
		project = strings.TrimSpace(p.Env(googleconfig.ProjectEnv))
	}
	if project == "" {
		typed, ok := p.Ask("Google Cloud project ID, or nothing to read it from the credentials", false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		project = strings.TrimSpace(typed)
	}
	if project != "" {
		fields[googleconfig.Project] = project
	}
	return credentials.Signed{Fields: fields}, nil
}

// Why returns a user-facing explanation when Vertex AI credentials are unavailable or incomplete.
func (s *vertexSource) Why(account credentials.Account) (string, bool) {
	if !s.owns(account) {
		return "", false
	}
	keyPath, _ := vertexPath(account)
	g, key, err := s.credentials(account, keyPath)
	if err != nil {
		return fmt.Sprintf("No Google credentials are available: %s Run gcloud auth application-default login on the computer icebath runs "+
			"on, set GOOGLE_APPLICATION_CREDENTIALS, or add a service account key in /providers.", strs.Sentence(err.Error())), true
	}
	if ignored(account, keyPath, g) {
		return fmt.Sprintf(leftOut, account.Provider.Label(), g.title), true
	}
	if last, failed := s.failing(key); failed {
		return "Vertex AI could not authenticate with Google: " + strs.Sentence(last.err.Error()), true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, _ := vertexTarget(account, g.project)
	switch {
	case g.absent:
		return missingADC + " Or add a service account key in /providers.", true
	case g.probe != nil && !g.probed:
		return "No Google credentials were found on the computer icebath runs on. The first request will check for Compute Engine metadata. " +
			"Run gcloud auth application-default login there, set GOOGLE_APPLICATION_CREDENTIALS, or add a service account key in /providers.", true
	case g.pending(project):
		return "The Google Cloud project will be resolved on the first request. Set Project in /providers to configure it now.", true
	case project == "":
		return fmt.Sprintf("No Google Cloud project is configured for Vertex AI. Set Project in /providers, set %s, or use credentials that "+
			"include a project.", googleconfig.ProjectEnv), true
	}
	return "", false
}
