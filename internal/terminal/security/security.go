package security

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

type checks struct{}

// Register adds security checks for saved sudo passwords, credential env passthrough, and sandbox credential files.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "terminal.sudo", Title: "Saved sudo password", Run: sudo},
		{Name: "terminal.passthrough", Title: "Command credentials", Run: passthrough},
		{Name: "terminal.files", Title: "Sandbox credential files", Run: files},
	}
}

// sudo checks whether a static sudo password is saved in configuration.
func sudo(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetString(terminalconfig.SudoPassword) == "" {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "Saved sudo password is active",
		About: "Any agent command can use the saved password to run as root. A malicious prompt could gain full access without a password prompt.",
		Fix:   "Clear Sudo in Terminal settings to enter the password once per session when needed."}
	_, setting, _ := cfg.Setting(terminalconfig.SudoPassword)
	switch source, variable := cfg.Source(setting); {
	case source == config.FromFile:
		finding.Repairs = "Clears the saved sudo password so sessions prompt when needed."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(terminalconfig.SudoPassword, nil); err != nil {
				return "", err
			}
			return "Cleared saved sudo password.", nil
		}
	case source == config.FromEnvironment && cfg.EnvOrigin(variable) == "":
		finding.Fix = "Remove " + variable + " from the profile .env file and startup environment."
		if _, held := cfg.Dotenv()[variable]; held {
			finding.Repairs = "Removes " + variable + " from the profile .env file."
			finding.Repair = func(context.Context) (string, error) {
				if _, err := cfg.RemoveEnv(variable); err != nil {
					return "", err
				}
				return "Removed " + variable + " from .env. Also remove it from the startup environment before restarting icebath.", nil
			}
		}
	case source == config.FromEnvironment:
		finding.Fix = "Remove " + variable + " from its secret store: " + cfg.EnvOrigin(variable) + "."
	}
	return []security.Finding{finding}, nil
}

// Matches environment variable names likely to hold secrets.
var secretName = lazyRegexp(`(?i)(?:^|_)(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PWD|CREDENTIALS?|AUTH|SESSION|COOKIE)(?:_|$)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// passthrough checks whether secret-like environment variables are exposed via env_passthrough.
func passthrough(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(terminalconfig.EnvPassthrough)
	var secret []string
	namePattern := secretName()
	for _, name := range listed {
		if name = strings.TrimSpace(name); config.Credential(name) || namePattern.MatchString(name) {
			secret = append(secret, name)
		}
	}
	if len(secret) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Agent commands receive " + strings.Join(secret, ", "),
		About:   "Passthrough exposes these variables to every agent command, allowing prompt-injected commands to read and exfiltrate them.",
		Fix:     "Remove them from Passthrough, and pass keys only to commands that need them.",
		Repairs: "Removes " + strings.Join(secret, ", ") + " from Passthrough.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(listed), func(name string) bool { return slices.Contains(secret, strings.TrimSpace(name)) })
			if err := cfg.Set(terminalconfig.EnvPassthrough, kept); err != nil {
				return "", err
			}
			return "Removed " + strings.Join(secret, ", ") + " from Passthrough.", nil
		}}}, nil
}

// Matches filenames commonly used for credentials or private keys.
var keyFile = lazyRegexp(`(?i)(?:^\.env(?:\..+)?$|\.pem$|\.key$|\.p12$|\.pfx$|^id_(?:rsa|ed25519|ecdsa|dsa)$|credentials|` +
	`secrets?|token|\.netrc$|auth\.json$)`)

// files checks whether credential or key files are copied into remote sandboxes.
func files(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(terminalconfig.CredentialFiles)
	secrets := cfg.Secrets()
	var keys []string
	filePattern := keyFile()
	for _, path := range listed {
		if filePattern.MatchString(filepath.Base(strings.TrimSpace(path))) || secrets.Marked(strings.TrimSpace(path)) {
			keys = append(keys, strings.TrimSpace(path))
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Key files are copied into remote sandboxes",
		About: "Files lists " + strings.Join(keys, ", ") + ", which are copied into remote sandboxes and remain accessible to those hosts and their operators for the sandbox lifetime.",
		Fix:   "Include only files required by sandbox commands, using dedicated sandbox-scoped keys."}}, nil
}
