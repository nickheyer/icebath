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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	zaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// probeCooldown is how long failed endpoint detection is cached; probeWait is the detection timeout.
const (
	probeCooldown = 5 * time.Minute
	probeWait     = 8 * time.Second
)

// source resolves the matching Z.AI endpoint for an API key and caches it per profile.
// Detection runs lazily before the first request unless a custom base URL is configured.
type source struct {
	keyed  credentials.Keyed
	config *config.Config
	mu     sync.Mutex
	// Cached endpoints keyed by profile/keyHash, and profiles loaded from disk.
	found map[string]string
	read  map[string]bool
	// Recent failed probe timestamps keyed by profile/keyHash.
	failed map[string]time.Time
}

func Register(registry *credentials.Registry, cfg *config.Config) {
	registry.Register(&source{keyed: credentials.Keyed{Provider: zaiconfig.Name, Variables: []string{zaiconfig.APIKeyEnv, zaiconfig.ZAIAPIKeyEnv,
		zaiconfig.ZDotAIAPIKeyEnv}}, config: cfg, found: map[string]string{}, read: map[string]bool{}, failed: map[string]time.Time{}})
}

// key returns the account's credential and cache key, or an empty cache key when a custom base URL is set.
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

// path returns the profile's Z.AI endpoint cache file path.
func (s *source) path(profile string) string {
	return filepath.Join(s.config.ProfileDir(profile), "cache", "zai_endpoints.json")
}

// stored reads cached key-hash-to-endpoint mappings from path.
func stored(path string) map[string]string {
	kept := map[string]string{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) <= 1<<20 {
		_ = json.Unmarshal(raw, &kept)
	}
	return kept
}

// endpoint returns the cached endpoint for id, loading the profile cache once. Caller must hold s.mu.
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

// Due reports whether id needs endpoint detection and is past the failure cooldown.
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

// Renew probes Z.AI endpoints for the account's API key and persists the matching endpoint.
func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !s.Due(account) {
		return false, nil
	}
	credential, id, _ := s.key(account)
	// Send the key using the provider's configured KeyHeader, matching normal requests and model listing.
	spec := account.Provider.Spec
	keyed := provider.Route{Mode: provider.ModeChatCompletions, Auth: spec.Auth, KeyHeader: spec.KeyHeader, Resolved: &spec}
	found := detect(ctx, account.Fields.Getenv, credential.APIKey, keyed)
	s.mu.Lock()
	defer s.mu.Unlock()
	if found == nil {
		s.failed[id] = time.Now()
		return true, errors.New("No Z.AI endpoint accepted the key; defaulting to the global endpoint.")
	}
	s.found[id] = found.Base
	profile, hash, _ := strings.Cut(id, "/")
	s.keep(profile, hash, found.Base)
	log.Info().Str("endpoint", found.Label).Str("address", found.Base).Str("profile", profile).Msg("Detected Z.AI endpoint for API key")
	return true, nil
}

// keep persists the detected endpoint for hash under a file lock to prevent concurrent overwrites.
func (s *source) keep(profile, hash, base string) {
	path := s.path(profile)
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to cache detected Z.AI endpoint")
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
		log.Warn().Err(err).Msg("Failed to cache detected Z.AI endpoint")
	}
}

// detect probes all Z.AI endpoints concurrently and returns the highest-priority match.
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

// probe checks whether key can list models and complete a minimal chat request on ep.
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
			log.Debug().Str("endpoint", ep.ID).Str("model", model).Err(err).Msg("Z.AI endpoint probe request failed")
			return false
		}
		response.Body.Close()
		switch response.StatusCode {
		case http.StatusOK:
			return true
		case http.StatusUnauthorized, http.StatusForbidden:
			log.Debug().Str("endpoint", ep.ID).Int("status", response.StatusCode).Msg("Z.AI endpoint rejected API key")
			return false
		}
		log.Debug().Str("endpoint", ep.ID).Str("model", model).Int("status", response.StatusCode).Msg("Z.AI endpoint rejected probe model")
	}
	return false
}

// listed returns the model IDs reported by ep's /models endpoint, or nil on error or auth failure.
func listed(ctx context.Context, client *http.Client, key string, keyed provider.Route, ep zaiconfig.Endpoint) []string {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.Base+"/models", nil)
	if err != nil {
		return nil
	}
	keyed.ModelsKeyForm().Set(request.Header, key)
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		log.Debug().Str("endpoint", ep.ID).Err(err).Msg("Failed to fetch Z.AI model listing during probe")
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		log.Debug().Str("endpoint", ep.ID).Int("status", response.StatusCode).Msg("Z.AI model listing rejected API key during probe")
		return nil
	}
	var reply struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reply); err != nil {
		log.Debug().Str("endpoint", ep.ID).Err(err).Msg("Failed to decode Z.AI model listing during probe")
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
