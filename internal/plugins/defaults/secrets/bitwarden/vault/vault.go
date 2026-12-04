// Bitwarden Password Manager as a source of website accounts for the vault, read through the bw program once unlocked
package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Longest one bw call may take
const timeout = 30 * time.Second

// Variable the master password reaches bw through, set on its process alone
const masterEnv = "ICEBATH_BW_MASTER"

// Variables of the profile a bw process sees: where it runs and keeps its data, and the proxy and authorities it reaches Bitwarden through
var kept = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"BITWARDENCLI_APPDATA_DIR", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR"}

func Register(registry *vault.Registry) {
	registry.Register(vault.Backends{{Name: bitwardenconfig.Name, Title: "Bitwarden", Installed: installed,
		Open: func(cfg *config.Config) vault.Manager { return manager{cfg: cfg} }}})
}

// The bw program the profile names, otherwise the one on the search path of its environment as found a moment ago, empty when there is none
func binary(cfg *config.Config) string {
	if pinned := strings.TrimSpace(cfg.GetString(bitwardenconfig.VaultBinary)); pinned != "" {
		return filepath.Clean(pinned)
	}
	return secrets.Which("bw", cfg.Getenv("PATH"))
}

// Whether the bw program is there: the one the profile names a file, otherwise one on the search path
func installed(cfg *config.Config) bool {
	path := binary(cfg)
	return path != "" && fsx.IsFile(path)
}

type manager struct {
	cfg *config.Config
}

func (manager) Ready() bool { return false }

func (m manager) bw() (string, error) {
	if found := binary(m.cfg); found != "" {
		return found, nil
	}
	return "", errors.New("bw, the Bitwarden command line tool, is not installed. Install it, or set Program in /settings under Autofill vault › Bitwarden.")
}

func (m manager) env(session string) map[string]string {
	env := map[string]string{"NO_COLOR": "1"}
	for _, name := range kept {
		if value, ok := m.cfg.LookupEnv(name); ok {
			env[name] = value
		}
	}
	if session != "" {
		env["BW_SESSION"] = session
	}
	return env
}

// Mints a session key with the master password, handed to bw through a variable of its process alone
func (m manager) Unlock(ctx context.Context, master string) (string, error) {
	bw, err := m.bw()
	if err != nil {
		return "", err
	}
	env := m.env("")
	env[masterEnv] = master
	out, err := secrets.Run(ctx, []string{bw, "unlock", "--raw", "--nointeraction", "--passwordenv", masterEnv}, env, timeout, "bw",
		fmt.Sprintf("bw did not answer within %s while unlocking.", strs.Span(timeout)), nil)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(out.Stdout)
	if out.Code != 0 || token == "" {
		detail := strs.Head(strings.TrimSpace(term.StripANSI(out.Stderr)), 200)
		if strings.Contains(strings.ToLower(detail), "not logged in") {
			detail = "bw is not signed in. Run bw login in a terminal once, then unlock again."
		}
		if detail == "" {
			detail = "bw gave no session key."
		}
		return "", fmt.Errorf("Bitwarden did not unlock: %s", strs.Sentence(detail))
	}
	return token, nil
}

// Output of one bw call, a locked or expired session answered as vault.ErrLocked
func (m manager) run(ctx context.Context, session string, args ...string) (string, error) {
	if session == "" {
		return "", vault.ErrLocked
	}
	bw, err := m.bw()
	if err != nil {
		return "", err
	}
	out, err := secrets.Run(ctx, append(append([]string{bw}, args...), "--nointeraction"), m.env(session), timeout, "bw",
		"bw did not answer within "+strs.Span(timeout)+".", nil)
	if err != nil {
		return "", err
	}
	if out.Code != 0 {
		detail := term.StripANSI(out.Stderr)
		if lowered := strings.ToLower(detail); strings.Contains(lowered, "locked") || strings.Contains(lowered, "session") {
			return "", vault.ErrLocked
		}
		return "", fmt.Errorf("bw stopped with an error: %s", strs.Sentence(strs.Head(strings.TrimSpace(detail), 200)))
	}
	return out.Stdout, nil
}

// Every account with an address, those set to never match left out
func (m manager) Items(ctx context.Context, session string) ([]vault.Item, error) {
	text, err := m.run(ctx, session, "list", "items")
	if err != nil {
		return nil, err
	}
	var listed []struct {
		ID      string `json:"id"`
		Type    int    `json:"type"`
		Name    string `json:"name"`
		Created string `json:"creationDate"`
		Login   *struct {
			Username *string `json:"username"`
			URIs     []struct {
				URI   *string `json:"uri"`
				Match *int    `json:"match"`
			} `json:"uris"`
		} `json:"login"`
	}
	if strings.TrimSpace(text) == "" {
		text = "[]"
	}
	if err := json.Unmarshal([]byte(text), &listed); err != nil {
		return nil, fmt.Errorf("bw printed a list of items icebath can't read: %v.", err)
	}
	out := []vault.Item{}
	for _, entry := range listed {
		if entry.Type != 1 || entry.Login == nil || entry.ID == "" {
			continue
		}
		var urls []string
		for _, uri := range entry.Login.URIs {
			if uri.URI != nil && (uri.Match == nil || *uri.Match != 5) {
				urls = append(urls, *uri.URI)
			}
		}
		username := ""
		if entry.Login.Username != nil {
			username = *entry.Login.Username
		}
		if item, ok := vault.Site(entry.ID, entry.Name, entry.Created, username, urls); ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (m manager) Password(ctx context.Context, session, id string) (string, error) {
	out, err := m.run(ctx, session, "get", "password", id)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(out, "\r\n"), nil
}

func (m manager) OTP(ctx context.Context, session, id string) (string, bool) {
	out, err := m.run(ctx, session, "get", "totp", id)
	if err != nil {
		return "", false
	}
	return vault.Code(out)
}
