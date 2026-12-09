package credentials

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	zaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How long a key no endpoint took is not probed again, and how long one probe may take
const (
	probeCooldown = 5 * time.Minute
	probeWait     = 8 * time.Second
)

// A Z.AI key, sent to the endpoint it belongs to: the one a probe of every endpoint found, kept by the key's hash in the cache of its
// profile, unless the provider is set to an address of its own. The probe sends a request with the key, so it runs only as a request is
// about to go out with a key no probe looked at yet, the way a sign-in is renewed: a look at the provider sends nothing, and reads the
// global endpoint until the first request finds the key's own
type source struct {
	keyed  credentials.Keyed
	config *config.Config
	mu     sync.Mutex
	// Endpoints found for the keys, by profile and the key's hash, with the profiles whose file was read
	found map[string]string
	read  map[string]bool
	// When a probe of each key of each profile found no endpoint
	failed map[string]time.Time
}

func Register(registry *credentials.Registry, cfg *config.Config) {
	registry.Register(&source{keyed: credentials.Keyed{Provider: zaiconfig.Name, Variables: []string{zaiconfig.APIKeyEnv, zaiconfig.ZAIAPIKeyEnv,
		zaiconfig.ZDotAIAPIKeyEnv}}, config: cfg, found: map[string]string{}, read: map[string]bool{}, failed: map[string]time.Time{}})
}

// Key of the account, and the name its endpoint is kept by in its profile when a probe picks the endpoint rather than an address of the
// provider's own. ok false for no key
func (s *source) key(account credentials.Account) (credential credentials.Credential, id string, ok bool) {
	credential, ok = s.keyed.Credential(account)
	if !ok {
		return credential, "", false
	}
	if account.Provider.Address.Set {
		return credential, "", true
	}
	sum := sha256.Sum256([]byte(credential.APIKey))
	return credential, account.Fields.Profile() + "/" + hex.EncodeToString(sum[:])[:16], true
}

// File of the profile the endpoints found for its keys are kept in
func (s *source) path(profile string) string {
	return filepath.Join(s.config.ProfileDir(profile), "cache", "zai_endpoints.json")
}

// Endpoints kept in the file, by the hash of each key
func stored(path string) map[string]string {
	kept := map[string]string{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) <= 1<<20 {
		_ = json.Unmarshal(raw, &kept)
	}
	return kept
}

// Endpoint found for the key of the name, the file of its profile read once. Empty for none. Called with mu held
func (s *source) endpoint(id string) string {
	profile, hash, _ := strings.Cut(id, "/")
	if !s.read[profile] {
		s.read[profile] = true
		for kept, base := range stored(s.path(profile)) {
			if _, known := s.found[profile+"/"+kept]; !known {
				s.found[profile+"/"+kept] = base
			}
		}
	}
	return s.found[profile+"/"+hash]
}

func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	credential, id, ok := s.key(account)
	if !ok || id == "" {
		return credential, ok
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	credential.BaseURL = cmp.Or(s.endpoint(id), zaiconfig.BaseURL)
	return credential, true
}

// Whether the key has no endpoint found yet and no probe of it found none a moment ago
func (s *source) Due(account credentials.Account) bool {
	_, id, ok := s.key(account)
	if !ok || id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at, failed := s.failed[id]
	return s.endpoint(id) == "" && (!failed || time.Since(at) >= probeCooldown)
}

// Probes every endpoint with the key and keeps the one that answers in the cache of the profile. The global one is used while none does
func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !s.Due(account) {
		return false, nil
	}
	credential, id, _ := s.key(account)
	// The probes send the key in the header the provider's Key header setting names, as its requests and listing do
	spec := account.Provider.Spec
	keyed := provider.Route{Mode: provider.ModeChatCompletions, Auth: spec.Auth, KeyHeader: spec.KeyHeader, Resolved: &spec}
	found := detect(ctx, account.Fields.Getenv, credential.APIKey, keyed)
	s.mu.Lock()
	defer s.mu.Unlock()
	if found == nil {
		s.failed[id] = time.Now()
		return true, errors.New("No endpoint of Z.AI took the key, so it goes to the global one.")
	}
	s.found[id] = found.Base
	profile, hash, _ := strings.Cut(id, "/")
	s.keep(profile, hash, found.Base)
	log.Info().Str("endpoint", found.Label).Str("address", found.Base).Str("profile", profile).Msg("Z.AI found the endpoint of a key")
	return true, nil
}

// Keeps the endpoint of the key in the file of the profile, under a lock beside it so two processes keeping theirs at once never lose one
func (s *source) keep(profile, hash, base string) {
	path := s.path(profile)
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		log.Warn().Err(err).Msg("The Z.AI endpoint found for a key could not be kept")
		return
	}
	defer release()
	kept := stored(path)
	kept[hash] = base
	raw, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(path, raw, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("The Z.AI endpoint found for a key could not be kept")
	}
}

// Endpoint of the highest priority that answers the key, every endpoint probed at once through the proxy of the environment
func detect(ctx context.Context, env httpx.Env, key string, keyed provider.Route) *zaiconfig.Endpoint {
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	client := credentials.Client(env, probeWait)
	type outcome struct {
		at int
		ok bool
	}
	results := make(chan outcome, len(zaiconfig.Endpoints))
	for i, ep := range zaiconfig.Endpoints {
		go func() { results <- outcome{i, probe(ctx, client, key, keyed, ep)} }()
	}
	done, ok := make([]bool, len(zaiconfig.Endpoints)), make([]bool, len(zaiconfig.Endpoints))
	for range zaiconfig.Endpoints {
		o := <-results
		done[o.at], ok[o.at] = true, o.ok
		for i := range zaiconfig.Endpoints {
			if !done[i] {
				break
			}
			if ok[i] {
				return &zaiconfig.Endpoints[i]
			}
		}
	}
	for i := range zaiconfig.Endpoints {
		if ok[i] {
			return &zaiconfig.Endpoints[i]
		}
	}
	return nil
}

// probe reports whether the endpoint takes the key: its model listing answers the key, and a one-token request with a model it lists is
// answered. The models are tried in the listing's order until one answers, and an endpoint that refuses the key itself is not asked
// further.
func probe(ctx context.Context, client *http.Client, key string, keyed provider.Route, ep zaiconfig.Endpoint) bool {
	for _, model := range listed(ctx, client, key, keyed, ep) {
		body, _ := json.Marshal(map[string]any{"model": model, "stream": false, "max_tokens": 1, "messages": []any{map[string]any{"role": "user",
			"content": "ping"}}})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.Base+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return false
		}
		keyed.KeyForm().Set(request.Header, key)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			log.Debug().Str("endpoint", ep.ID).Str("model", model).Err(err).Msg("A Z.AI endpoint probe failed")
			return false
		}
		response.Body.Close()
		switch response.StatusCode {
		case http.StatusOK:
			return true
		case http.StatusUnauthorized, http.StatusForbidden:
			log.Debug().Str("endpoint", ep.ID).Int("status", response.StatusCode).Msg("A Z.AI endpoint refused the key")
			return false
		}
		log.Debug().Str("endpoint", ep.ID).Str("model", model).Int("status", response.StatusCode).Msg("A Z.AI endpoint refused the probe")
	}
	return false
}

// listed returns the endpoint's model ids for the key, in its order. It is empty when the endpoint refuses the key or its
// reply has no data array of models.
func listed(ctx context.Context, client *http.Client, key string, keyed provider.Route, ep zaiconfig.Endpoint) []string {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.Base+"/models", nil)
	if err != nil {
		return nil
	}
	keyed.ModelsKeyForm().Set(request.Header, key)
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		log.Debug().Str("endpoint", ep.ID).Err(err).Msg("A Z.AI endpoint's model listing could not be read")
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		log.Debug().Str("endpoint", ep.ID).Int("status", response.StatusCode).Msg("A Z.AI endpoint's model listing refused the key")
		return nil
	}
	var reply struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reply); err != nil {
		log.Debug().Str("endpoint", ep.ID).Err(err).Msg("A Z.AI endpoint's model listing is not a data array of models")
		return nil
	}
	var ids []string
	for _, model := range reply.Data {
		if id := strings.TrimSpace(model.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
