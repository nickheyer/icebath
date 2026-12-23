package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Application Default Credentials sources: the metadata server of Cloud Run, GCE and GKE, and how long to wait for it to answer.
const (
	metadataURL   = "http://metadata.google.internal/computeMetadata/v1"
	metadataLimit = 3 * time.Second
)

// userCredentials holds an authorized_user Application Default Credentials file written by gcloud auth application-default login.
type userCredentials struct {
	Type    string `json:"type"`
	Client  string `json:"client_id"`
	Secret  string `json:"client_secret"`
	Refresh string `json:"refresh_token"`
	Project string `json:"quota_project_id"`
}

// credentials sets how the app authenticates: the configured service account key, otherwise Application Default Credentials in the
// order Google client libraries use: the GOOGLE_APPLICATION_CREDENTIALS file of this profile, the gcloud well-known file, then the
// workload identity of the metadata server.
func (a *app) credentials(ctx context.Context, cfg *config.Config) error {
	if value := strings.TrimSpace(cfg.GetString(chatconfig.ServiceAccount)); value != "" {
		if err := a.load(value); err != nil {
			return err
		}
		a.tokenURI = strs.Filled(a.account.TokenURI, chatconfig.DefaultTokenURL)
		a.token = &wire.Token{Fetch: a.signIn}
		return nil
	}
	path := strings.TrimSpace(cfg.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	if path == "" {
		path = wellKnown(cfg)
	}
	if path != "" {
		if data, err := os.ReadFile(fsx.ExpandHome(path)); err == nil {
			return a.fromFile(data, path)
		} else if cfg.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" {
			return fmt.Errorf("Unable to read GOOGLE_APPLICATION_CREDENTIALS at %s: %w. Fix the path or set Service account in "+
				"/settings google chat.", path, err)
		}
	}
	project, err := a.metadata(ctx, "/project/project-id")
	if err != nil {
		return errors.New("No service account is configured and Application Default Credentials are unavailable. Set Service account " +
			"in /settings google chat, run gcloud auth application-default login, or run on Google Cloud with a service account.")
	}
	a.account.Project = strings.TrimSpace(project)
	a.token = &wire.Token{Fetch: a.workload}
	return nil
}

// wellKnown returns the gcloud Application Default Credentials file path, or "" when it does not exist.
func wellKnown(cfg *config.Config) string {
	folder := strings.TrimSpace(cfg.Getenv("CLOUDSDK_CONFIG"))
	if folder == "" {
		if runtime.GOOS == "windows" {
			folder = filepath.Join(cfg.Getenv("APPDATA"), "gcloud")
		} else if home, err := os.UserHomeDir(); err == nil {
			folder = filepath.Join(home, ".config", "gcloud")
		}
	}
	if folder == "" {
		return ""
	}
	path := filepath.Join(folder, "application_default_credentials.json")
	if !fsx.IsFile(path) {
		return ""
	}
	return path
}

// fromFile authenticates with an Application Default Credentials file: a service account key or gcloud user credentials.
func (a *app) fromFile(data []byte, path string) error {
	var kind struct {
		Type string `json:"type"`
	}
	json.Unmarshal(data, &kind)
	switch kind.Type {
	case "service_account":
		if err := a.load(string(data)); err != nil {
			return err
		}
		a.tokenURI = strs.Filled(a.account.TokenURI, chatconfig.DefaultTokenURL)
		a.token = &wire.Token{Fetch: a.signIn}
		return nil
	case "authorized_user":
		var user userCredentials
		if err := json.Unmarshal(data, &user); err != nil || user.Client == "" || user.Refresh == "" {
			return fmt.Errorf("The Application Default Credentials file at %s is incomplete. Run gcloud auth application-default login "+
				"again.", path)
		}
		a.account.Project = user.Project
		a.token = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
			return a.grant(ctx, chatconfig.DefaultTokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {user.Refresh},
				"client_id": {user.Client}, "client_secret": {user.Secret}})
		}}
		return nil
	}
	return fmt.Errorf("The Application Default Credentials file at %s has type %q, which Google Chat cannot use. Use a service account "+
		"key or gcloud user credentials.", path, kind.Type)
}

// metadata reads a value from the Google Cloud metadata server.
func (a *app) metadata(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL+path, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Metadata-Flavor", "Google")
	// The metadata server is link-local, so the request never goes through a configured proxy.
	response, err := httpx.Client(httpx.Unproxied(a.link.Env()), metadataLimit).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Metadata-Flavor") != "Google" {
		return "", fmt.Errorf("the metadata server answered HTTP %d", response.StatusCode)
	}
	return string(body), nil
}

// workload fetches an access token for the attached service account from the metadata server.
func (a *app) workload(ctx context.Context) (string, time.Duration, error) {
	raw, err := a.metadata(ctx, "/instance/service-accounts/default/token?scopes="+url.QueryEscape(strings.ReplaceAll(botScopes, " ", ",")))
	if err != nil {
		return "", 0, err
	}
	var granted struct {
		Token   string `json:"access_token"`
		Seconds int    `json:"expires_in"`
	}
	if err := json.Unmarshal([]byte(raw), &granted); err != nil || granted.Token == "" {
		return "", 0, errors.New("the metadata server returned no access token")
	}
	return granted.Token, time.Duration(granted.Seconds) * time.Second, nil
}
