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
	// A token this close to its expiry is renewed before it is used
	early = 5 * time.Minute
	// How long a failure to mint a token, or to find what only Google's services tell, is believed before trying again
	failedFor = time.Minute
)

// Google credentials of the Vertex provider: a service account key the account or a variable names, otherwise Application Default
// Credentials, each minting the access tokens of the Vertex OpenAI compatible API. Reading them never goes over the network or runs a
// program, so a look at the provider never waits: what only Google's services or gcloud tell, the Compute Engine machine and a project
// nothing here names, is found by the renewal before the first request, as minting is
type source struct {
	mu sync.Mutex
	// Credentials by the profile, the file and the content they were read from, the Compute Engine machine's by no file
	loaded map[string]*google
	// When minting, or finding, failed last for each of them, and why
	failed map[string]failure
	// Digest of each file credentials are read from, by its path, read again once the file changes
	sums credentials.Files[fileSum]
}

// Digest of the content of a file credentials are read from, or why it can't be read
type fileSum struct {
	sum string
	err error
}

// Content of a file credentials are read from, an error saying why when it can't be read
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

// Part of the key of the credentials of a file its content gives
func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// Forgets the failures older than they are believed, called with mu held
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

// Path of the service account key the account uses: its own, otherwise VERTEX_CREDENTIALS_PATH, otherwise GOOGLE_APPLICATION_CREDENTIALS,
// each only when the file is there. Empty for Application Default Credentials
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

// Variables of the account's profile that Google's credentials read, those the provider ignores left out, and every one of them for the
// programs they run
func environ(account credentials.Account) environment {
	return environment{lookup: func(name string) (string, bool) {
		if account.Ignores(name) {
			return "", false
		}
		return account.Fields.LookupEnv(name)
	}, all: account.Fields.Environ}
}

// Credentials of the key file, otherwise of Application Default Credentials, as the files on this computer and the profile's variables give
// them: read again whenever the file they come from changes, and kept apart for each profile. With the key their minting and finding are
// remembered by
func (s *source) credentials(account credentials.Account, keyPath string) (*google, string, error) {
	e := environ(account)
	from := keyPath
	if from == "" {
		from = adcPath(e)
	}
	scope := account.Fields.Profile() + "|" + from + "#"
	key, raw := scope, []byte(nil)
	if from != "" {
		// The file is read again for its digest only once it changed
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

// Failure of minting or finding for the key believed still, a minute at most
func (s *source) failing(key string) (failure, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.failed[key]
	return last, ok && time.Since(last.at) < failedFor
}

// Remembers a failure of minting or finding for the key, or forgets the last one for nil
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

// Why the provider takes no credential from the sign-in of Application Default Credentials it leaves out, by its label and the sign-in
const leftOut = "%s ignores the Google sign-in from %s. Turn it on again in /providers, or add a service account key there."

// Whether the provider leaves out the sign-in Application Default Credentials found outside its variables, gcloud's or the Compute Engine
// machine's
func ignored(account credentials.Account, keyPath string, g *google) bool {
	return keyPath == "" && account.Ignores(g.title)
}

// Project and region the account's requests go to: the account's project, otherwise the provider's, otherwise the project of its
// credentials; the provider's region, otherwise the global one
func target(account credentials.Account, project string) (string, string) {
	own := ""
	if account.Name != "" {
		own = strings.TrimSpace(account.Fields.GetString(vertexconfig.Project))
	}
	return cmp.Or(own, strings.TrimSpace(account.Provider.Settings.GetString(vertexconfig.Project)), project),
		strings.TrimSpace(account.Provider.Settings.GetString(vertexconfig.Region))
}

// Address of the OpenAI compatible Vertex API of a project and region: the bare host for the global region, the multi-region host for us and eu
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

// Access token last minted for the account, with the address of its project's API, read as it is kept: a look at the provider mints and
// finds nothing, the renewal before a request minting a token when none is kept or it is about to expire, and finding first what only
// Google's services or gcloud tell. While no token is kept, the credential signs a request that goes out regardless with one minted then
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

// Signer of a request with a token of the credential, minted as the request goes out when none is kept or the one kept ran out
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

// Mints a token, remembering a failure so it isn't tried again for a minute. The caller holds the credential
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

// find looks up, once, the facts that only Google's services or gcloud provide before the credential can be used for the named project:
// whether this is a Compute Engine machine, and the project when it is not set on this computer. A failure is remembered like a minting
// failure. The caller must lock g.mu
func (s *source) find(ctx context.Context, g *google, key, project string) error {
	if g.probe != nil && !g.probed {
		g.probed, g.absent = true, !g.probe(ctx)
	}
	if g.absent || project != "" || g.lookup == nil || g.looked {
		return nil
	}
	found, err := g.lookup(ctx)
	if err != nil {
		err = fmt.Errorf("The Google Cloud project of these credentials could not be found: %w", err)
		s.remember(key, err)
		return err
	}
	g.project, g.looked = cmp.Or(found, g.project), true
	return nil
}

// Whether a request to Vertex needs the renewal first: something only Google's services tell is still to be found, or no token is kept, or
// the one kept is about to expire, unless either failed a moment ago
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

// Finds what is still to be found and mints a new token now: before a request when either is due, and after Vertex refused the last token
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
		// Finding the project of an external account minted the token it asked with
		return true, nil
	}
	return true, s.mint(ctx, g, key)
}

// Service account key a file holds, read and checked to be one
type serviceKey struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	ProjectID   string `json:"project_id"`
}

// Sign-in of a Vertex account with a Google service account key, whose path the account keeps
var ServiceAccount = credentials.SignIn{Spec: vertexconfig.Name, Title: "Google service account key", Type: credentials.APIKey, Run: serviceAccountKey}

func serviceAccountKey(p *credentials.Prompter) (credentials.Signed, error) {
	keyPath := p.Option("key")
	if keyPath == "" {
		typed, ok := p.Ask("Service account key file, a JSON file: ", false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		keyPath = strings.TrimSpace(typed)
	}
	if keyPath == "" {
		return credentials.Signed{}, errors.New("No key file was given, so nothing was added.")
	}
	// The one rule of a path: the whole path, ~ the home folder, the file there
	located, err := vertexconfig.KeyFile.Located(keyPath)
	if err != nil {
		return credentials.Signed{}, err
	}
	keyPath = located.(string)
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("The key file %s can't be read: %v.", keyPath, err)
	}
	var key serviceKey
	if json.Unmarshal(raw, &key) != nil || key.Type != "service_account" || key.ClientEmail == "" || key.PrivateKey == "" {
		return credentials.Signed{}, fmt.Errorf("%s is not a Google service account key, which has \"type\": \"service_account\", client_email "+
			"and private_key. Create a key in the Google Cloud console under IAM & Admin › Service accounts › Keys.", keyPath)
	}
	p.Say("✓ Saved the service account %s of the project %s as this account's key.", key.ClientEmail, key.ProjectID)
	return credentials.Signed{Fields: map[string]any{vertexconfig.CredentialsPath: keyPath}, Identity: key.ClientEmail}, nil
}

// Why the account has no credential: the Google credentials that couldn't be loaded, the sign-in the provider leaves out, what couldn't be
// minted or found, what the first request still finds, or the project none names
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
		return fmt.Sprintf("No Google sign-in can be used: %s Run `gcloud auth application-default login`, set GOOGLE_APPLICATION_CREDENTIALS, "+
			"or add a service account key in /providers.", strs.Sentence(err.Error())), true
	}
	if ignored(account, keyPath, g) {
		return fmt.Sprintf(leftOut, account.Provider.Label(), g.title), true
	}
	if last, failed := s.failing(key); failed {
		return "Vertex AI can't use its Google sign-in: " + strs.Sentence(last.err.Error()), true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	project, _ := target(account, g.project)
	switch {
	case g.absent:
		return missingADC + " Or add a service account key in /providers.", true
	case g.probe != nil && !g.probed:
		return "No Google sign-in was found on this computer, so the first request asks whether it is a Compute Engine machine. Run `gcloud " +
			"auth application-default login`, set GOOGLE_APPLICATION_CREDENTIALS, or add a service account key in /providers.", true
	case g.pending(project):
		return "The first request finds the Google Cloud project of these credentials. Set its Project in /providers to name it now.", true
	case project == "":
		return fmt.Sprintf("No Google Cloud project is known for Vertex AI. Set its Project in /providers, or %s, or use credentials that "+
			"include a project.", vertexconfig.ProjectEnv), true
	}
	return "", false
}
