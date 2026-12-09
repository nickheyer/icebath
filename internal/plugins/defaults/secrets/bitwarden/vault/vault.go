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
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// timeout is the time limit for one bw call
const timeout = 30 * time.Second

// masterEnv is the variable that passes the master password to bw. icebath sets it on the bw process only.
const masterEnv = "ICEBATH_BW_MASTER"

// errorChars is the most characters of the error text from bw that an error quotes, so a flood of output from bw never fills a warning
const errorChars = 200

// kept lists the profile variables that a bw process sees: where bw runs and keeps its data, and the proxy and certificate authorities
// bw uses to reach Bitwarden
var kept = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"BITWARDENCLI_APPDATA_DIR", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// Register adds Bitwarden Password Manager to the vault registry as a source of website accounts. icebath reads the accounts through the
// bw program after the user unlocks the vault.
func Register(registry *vault.Registry) {
	registry.Register(vault.Backends{{Name: bitwardenconfig.Name, Title: "Bitwarden", Installed: installed,
		Open: func(cfg *config.Config) vault.Manager { return manager{cfg: cfg} }}})
}

// binary returns the path to the bw program that the profile sets, otherwise the bw program on the search path in the profile
// environment at this moment. The path is empty when neither exists.
func binary(cfg *config.Config) string {
	if pinned := strings.TrimSpace(cfg.GetString(bitwardenconfig.VaultBinary)); pinned != "" {
		return filepath.Clean(pinned)
	}
	return secrets.Which("bw", cfg.Getenv("PATH"))
}

// installed reports whether the bw program exists: the program file that the profile sets, otherwise a bw program on the search path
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

// Unlock mints a session key with the master password. The password reaches bw through masterEnv, a variable set on the bw process
// only.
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
		return "", unlockError(out.Stderr)
	}
	return token, nil
}

// unlockError returns the error for an unlock without a session key. The error text from bw loses its CSI and OSC sequences through
// term.ScrubANSI, which also removes an OSC that bw left open, and jsonx.PyStrip trims both ends the way Python's str.strip does. Only
// the first errorChars characters of what is left count, for the sign-in check too.
func unlockError(stderr string) error {
	detail := strs.Head(jsonx.PyStrip(term.ScrubANSI(stderr)), errorChars)
	if strings.Contains(strings.ToLower(detail), "not logged in") {
		detail = "bw is not signed in. Run bw login in a terminal once, then unlock again."
	}
	if detail == "" {
		detail = "bw did not return a session key."
	}
	return fmt.Errorf("Bitwarden did not unlock: %s", strs.Sentence(detail))
}

// run returns the output of one bw call, and vault.ErrLocked for a locked or expired session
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
		return "", runError(out.Stderr)
	}
	return out.Stdout, nil
}

// runError returns the error for a failed bw call: vault.ErrLocked when the error text mentions a lock or a session anywhere, otherwise
// the first errorChars characters of the error text without its CSI and OSC sequences, which term.ScrubANSI removes
func runError(stderr string) error {
	detail := term.ScrubANSI(stderr)
	if lowered := strings.ToLower(detail); strings.Contains(lowered, "locked") || strings.Contains(lowered, "session") {
		return vault.ErrLocked
	}
	return fmt.Errorf("bw stopped with an error: %s", strs.Sentence(strs.Head(detail, errorChars)))
}

// Items returns every login account with an address, and drops each address that is set to never match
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
