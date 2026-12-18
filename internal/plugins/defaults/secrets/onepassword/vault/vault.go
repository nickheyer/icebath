// Package vault implements a 1Password autofill vault backend using the op CLI.
package vault

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// timeout caps a single op CLI invocation.
const timeout = 30 * time.Second

func Register(registry *vault.Registry) {
	registry.Register(vault.Backends{{Name: onepasswordconfig.Name, Title: "1Password",
		Installed: func(cfg *config.Config) bool {
			return onepasswordsecrets.Find(pinnedBinary(cfg), cfg.Getenv("PATH")) != ""
		},
		Open: open}})
}

// pinnedBinary returns the configured vault op binary path or program name, expanding home-relative paths.
func pinnedBinary(cfg *config.Config) string {
	raw := strings.TrimSpace(cfg.GetString(onepasswordconfig.VaultBinary))
	if raw == "" {
		return ""
	}
	return cmp.Or(strings.TrimSpace(cfg.GetPath(onepasswordconfig.VaultBinary)), raw)
}

func open(cfg *config.Config) vault.Manager {
	tokenEnv := strings.TrimSpace(cfg.GetString(onepasswordconfig.VaultTokenEnv))
	if tokenEnv == "" {
		tokenEnv = onepasswordconfig.DefaultTokenEnv
	}
	return &manager{cfg: cfg, account: strings.TrimSpace(cfg.GetString(onepasswordconfig.VaultAccount)), service: strings.TrimSpace(cfg.Getenv(tokenEnv)),
		vaults: map[string]string{}}
}

type manager struct {
	cfg     *config.Config
	account string
	// service is the optional service account token that bypasses interactive unlock.
	service string
	mu      sync.Mutex
	// vaults caches the vault ID for each listed item ID.
	vaults map[string]string
}

func (m *manager) Ready() bool { return m.service != "" }

func (m *manager) op() (string, error) {
	// A profile a plugin runs elsewhere runs no program its config names on this host: that backend writes the Program setting.
	if away := m.cfg.Away(); away != nil {
		return "", errors.New(away.Error())
	}
	if found := onepasswordsecrets.Find(pinnedBinary(m.cfg), m.cfg.Getenv("PATH")); found != "" {
		return found, nil
	}
	return "", errors.New("The 1Password CLI (op) is not installed. Install it or set Program in /settings under Autofill vault › 1Password.")
}

// env builds the child environment for op with allowed variables, account, and optional service account token.
func (m *manager) env() map[string]string {
	env := map[string]string{"NO_COLOR": "1"}
	for _, name := range onepasswordsecrets.Allowed {
		if value, ok := m.cfg.LookupEnv(name); ok && value != "" {
			env[name] = value
		}
	}
	if m.account != "" {
		env["OP_ACCOUNT"] = m.account
	}
	if m.service != "" {
		env["OP_SERVICE_ACCOUNT_TOKEN"] = m.service
	}
	return env
}

// granted reads the session variable op signin prints for a shell to evaluate: the variable's name, which is OP_SESSION_ and the ID op
// gives the account, and the session token it is set to. It reads the export line POSIX shells take, the $env: line PowerShell takes
// and a set command.
// It is compiled on first use.
var granted = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(OP_SESSION_[A-Za-z0-9_]+)(?:\s*=\s*|\s+)["']?([^"'\s;]+)`)
})

// ambient marks a vault session backed by the 1Password desktop app, which does not require a session environment variable.
const ambient = "app"

// issued parses op signin stdout into "OP_SESSION_<id>=<token>", or returns "" if none was printed.
func issued(stdout string) string {
	session := granted()
	for line := range strings.Lines(stdout) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if found := session.FindStringSubmatch(line); found != nil {
			return found[1] + "=" + found[2]
		}
	}
	return ""
}

// Unlock exchanges the master password on stdin for an op session and verifies sign-in. The returned session encodes the
// environment variable name so subsequent commands pass the token via environment variables rather than command-line arguments.
func (m *manager) Unlock(ctx context.Context, master string) (string, error) {
	if m.service != "" {
		_, err := m.run(ctx, "", "whoami")
		return "", err
	}
	op, err := m.op()
	if err != nil {
		return "", err
	}
	argv := []string{op, "signin"}
	if m.account != "" {
		argv = append(argv, "--account", m.account)
	}
	out, err := secrets.Run(ctx, argv, m.env(), timeout, "op", fmt.Sprintf("op timed out after %s while unlocking.", strs.Span(timeout)),
		strings.NewReader(master+"\n"))
	if err != nil {
		return "", err
	}
	if out.Code != 0 {
		return "", unlockError(out.Stderr)
	}
	// When the 1Password desktop app handles sign-in, op omits the session variable and runs authenticated without an explicit token.
	session := cmp.Or(issued(out.Stdout), ambient)
	checked, err := m.call(ctx, session, "whoami")
	if err != nil {
		return "", err
	}
	if checked.Code != 0 {
		return "", unlockError(cmp.Or(strings.TrimSpace(checked.Stderr), out.Stderr))
	}
	return session, nil
}

// unlockError formats an unlock failure using the first ErrorChars scrubbed stderr characters.
func unlockError(stderr string) error {
	detail := onepasswordsecrets.Quoted(stderr)
	if detail == "" {
		detail = "op did not return a session token."
	}
	return fmt.Errorf("1Password did not unlock: %s", strs.Sentence(detail))
}

// call runs an op command signed in with session and returns what op wrote. The session token goes into the environment variable op
// named for it at sign-in: a command line can be read by every local user and by any process the agent starts, the environment only by
// the user icebath runs as.
func (m *manager) call(ctx context.Context, session string, args ...string) (secrets.Output, error) {
	env := m.env()
	if m.service == "" && session != ambient {
		name, token, ok := strings.Cut(session, "=")
		if !ok || !strings.HasPrefix(name, "OP_SESSION_") || token == "" {
			return secrets.Output{}, vault.ErrLocked
		}
		env[name] = token
	}
	op, err := m.op()
	if err != nil {
		return secrets.Output{}, err
	}
	argv := make([]string, 0, 1+len(args)+2)
	argv = append(argv, op)
	argv = append(argv, args...)
	if m.account != "" {
		argv = append(argv, "--account", m.account)
	}
	return secrets.Run(ctx, argv, env, timeout, "op", "op timed out after "+strs.Span(timeout)+".", nil)
}

// run executes an op command and maps session failures to vault.ErrLocked.
func (m *manager) run(ctx context.Context, session string, args ...string) (string, error) {
	out, err := m.call(ctx, session, args...)
	if err != nil {
		return "", err
	}
	if out.Code != 0 {
		return "", runError(out.Stderr, m.service != "")
	}
	return out.Stdout, nil
}

// runError maps unauthenticated op failures without a service token to vault.ErrLocked, or formats the scrubbed stderr.
func runError(stderr string, service bool) error {
	detail := onepasswordsecrets.Scrub(stderr)
	lowered := strings.ToLower(detail)
	if !service && (strings.Contains(lowered, "session") || strings.Contains(lowered, "sign in") || strings.Contains(lowered, "not signed in")) {
		return vault.ErrLocked
	}
	return fmt.Errorf("op failed: %s", strs.Sentence(strs.Head(detail, onepasswordsecrets.ErrorChars)))
}

// Items lists all Login items with URLs and caches each item's vault ID.
func (m *manager) Items(ctx context.Context, session string) ([]vault.Item, error) {
	text, err := m.run(ctx, session, "item", "list", "--categories", "Login", "--format", "json")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		text = "[]"
	}
	var listed []struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Created string `json:"created_at"`
		Extra   string `json:"additional_information"`
		Vault   *struct {
			ID string `json:"id"`
		} `json:"vault"`
		URLs []struct {
			Href string `json:"href"`
		} `json:"urls"`
	}
	if err := json.Unmarshal([]byte(text), &listed); err != nil {
		return nil, fmt.Errorf("op returned unreadable item JSON: %v.", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vaults = map[string]string{}
	out := []vault.Item{}
	for _, entry := range listed {
		if entry.ID == "" {
			continue
		}
		if entry.Vault != nil {
			m.vaults[entry.ID] = entry.Vault.ID
		} else {
			m.vaults[entry.ID] = ""
		}
		var urls []string
		for _, u := range entry.URLs {
			if u.Href != "" {
				urls = append(urls, u.Href)
			}
		}
		if item, ok := vault.Site(entry.ID, entry.Title, entry.Created, entry.Extra, urls); ok {
			out = append(out, item)
		}
	}
	return out, nil
}

// selector returns op item get target flags including the cached vault ID if known.
func (m *manager) selector(ctx context.Context, session, id string) ([]string, error) {
	m.mu.Lock()
	_, listed := m.vaults[id]
	m.mu.Unlock()
	if !listed {
		if _, err := m.Items(ctx, session); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	in, listed := m.vaults[id]
	if !listed {
		return nil, errors.New("That 1Password account is no longer in the list. Refresh the account list and select it again.")
	}
	if in != "" {
		return []string{id, "--vault", in}, nil
	}
	return []string{id}, nil
}

func (m *manager) Password(ctx context.Context, session, id string) (string, error) {
	target, err := m.selector(ctx, session, id)
	if err != nil {
		return "", err
	}
	out, err := m.run(ctx, session, append(append([]string{"item", "get"}, target...), "--fields", "label=password", "--reveal")...)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(out, "\r\n"), nil
}

func (m *manager) OTP(ctx context.Context, session, id string) (string, bool) {
	target, err := m.selector(ctx, session, id)
	if err != nil {
		return "", false
	}
	out, err := m.run(ctx, session, append(append([]string{"item", "get"}, target...), "--otp")...)
	if err != nil {
		return "", false
	}
	return vault.Code(out)
}
