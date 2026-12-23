package vault

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// timeout is the time limit for one bw call
const timeout = 30 * time.Second

// masterEnv is the child-only environment variable used to pass the master password to bw.
const masterEnv = "ICEBATH_BW_MASTER"

// errorChars limits how many characters of bw error output are quoted in returned errors.
const errorChars = 200

// kept lists the profile environment variables forwarded to bw for data directories, proxies, and TLS roots.
var kept = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"BITWARDENCLI_APPDATA_DIR", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// Register adds Bitwarden Password Manager to the vault registry for reading website accounts through the bw program.
func Register(registry *vault.Registry) {
	registry.Register(vault.Backends{{Name: bitwardenconfig.Name, Title: "Bitwarden", Installed: installed,
		Open: func(cfg *config.Config) vault.Manager { return manager{cfg: cfg} }}})
}

// Binary returns the bw executable path for cfg (configured path or first match on PATH), or "" if unavailable.
func Binary(cfg *config.Config) string {
	raw := strings.TrimSpace(cfg.GetString(bitwardenconfig.VaultBinary))
	if raw == "" {
		return secrets.Which("bw", cfg.Getenv("PATH"))
	}
	pinned := cmp.Or(strings.TrimSpace(cfg.GetPath(bitwardenconfig.VaultBinary)), fsx.ExpandHome(raw))
	if !strings.ContainsAny(pinned, `/\`) {
		return secrets.Which(pinned, cfg.Getenv("PATH"))
	}
	if !filepath.IsAbs(pinned) || !fsx.Executable(pinned) {
		return ""
	}
	return filepath.Clean(pinned)
}

// installed reports whether the configured or PATH-discovered bw executable exists and is executable.
func installed(cfg *config.Config) bool {
	return Binary(cfg) != ""
}

type manager struct {
	cfg *config.Config
}

func (manager) Ready() bool { return false }

func (m manager) bw() (string, error) {
	// A profile a plugin runs elsewhere runs no program its config names on this host: that backend writes the Program setting.
	if away := m.cfg.Away(); away != nil {
		return "", errors.New(away.Error())
	}
	if found := Binary(m.cfg); found != "" {
		return found, nil
	}
	return "", errors.New("bw, the Bitwarden CLI, is not installed. Install it, or set " + bitwardenconfig.VaultBinary +
		" to where bw is with /settings.")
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

// Unlock unlocks the vault using the master password via masterEnv and returns a session key.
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

// unlockError scrubs ANSI CSI/OSC sequences and whitespace, trims to errorChars, and maps unauthenticated bw errors to a login hint.
func unlockError(stderr string) error {
	detail := strs.Head(jsonx.PyStrip(safetext.ScrubANSI(stderr)), errorChars)
	if strings.Contains(strings.ToLower(detail), "not logged in") {
		detail = "bw is not signed in. Run bw login in a terminal once, then unlock again."
	}
	if detail == "" {
		detail = "bw did not return a session key."
	}
	return fmt.Errorf("Bitwarden did not unlock: %s", strs.Sentence(detail))
}

// run executes bw with the given session key, returning vault.ErrLocked when the session is locked or expired.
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

// runError maps locked/session errors to vault.ErrLocked and otherwise returns a truncated ANSI-scrubbed error.
func runError(stderr string) error {
	detail := safetext.ScrubANSI(stderr)
	if lowered := strings.ToLower(detail); strings.Contains(lowered, "locked") || strings.Contains(lowered, "session") {
		return vault.ErrLocked
	}
	return fmt.Errorf("bw stopped with an error: %s", strs.Sentence(strs.Head(detail, errorChars)))
}

// Items lists all login items with URLs, omitting URIs configured to never match (match == 5).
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
		return nil, fmt.Errorf("failed to parse bw item list: %w", err)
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
