package security

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

type checks struct{}

// What the agent's commands are handed that they should not have: the sudo password, keys passed through to them, and files of keys copied
// into remote sandboxes
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "terminal.sudo", Title: "The sudo password", Run: sudo},
		{Name: "terminal.passthrough", Title: "Keys commands see", Run: passthrough},
		{Name: "terminal.files", Title: "Files sandboxes are given", Run: files},
	}
}

// Whether the sudo password is kept for the agent's commands, which then take every right on this computer whenever they ask
func sudo(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetString(terminalconfig.SudoPassword) == "" {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "Your sudo password is kept for the agent's commands",
		About: "Any command the agent runs can use it to take every right on this computer, so a prompt that tricks the agent runs as root " +
			"with nobody typing a password.",
		Fix: "Clear Sudo in the settings of the terminal, and you are asked for the password once in each session that needs it."}
	_, setting, _ := cfg.Setting(terminalconfig.SudoPassword)
	switch source, variable := cfg.Source(setting); {
	case source == config.FromFile:
		finding.Repairs = "Clears Sudo, so the password is asked for in each session that needs it."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(terminalconfig.SudoPassword, nil); err != nil {
				return "", err
			}
			return "Sudo is cleared.", nil
		}
	case source == config.FromEnvironment && cfg.EnvOrigin(variable) == "":
		finding.Fix = "Take " + variable + " out of the .env of the profile and of the environment icebath starts in."
		if _, held := cfg.Dotenv()[variable]; held {
			finding.Repairs = "Takes " + variable + " out of the .env of the profile."
			finding.Repair = func(context.Context) (string, error) {
				if _, err := cfg.RemoveEnv(variable); err != nil {
					return "", err
				}
				return variable + " is out of the .env. Start icebath without it in the environment too.", nil
			}
		}
	case source == config.FromEnvironment:
		finding.Fix = "Take " + variable + " out of the secret store that supplies it, " + cfg.EnvOrigin(variable) + "."
	}
	return []security.Finding{finding}, nil
}

// Words in the name of a variable that holds a secret
var secretName = regexp.MustCompile(`(?i)(?:^|_)(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PWD|CREDENTIALS?|AUTH|SESSION|COOKIE)(?:_|$)`)

// Whether variables that hold keys are passed through to the agent's commands, which then read them, send them anywhere and leave them in
// their output
func passthrough(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(terminalconfig.EnvPassthrough)
	var secret []string
	for _, name := range listed {
		if name = strings.TrimSpace(name); config.Credential(name) || secretName.MatchString(name) {
			secret = append(secret, name)
		}
	}
	if len(secret) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The agent's commands see " + strings.Join(secret, ", "),
		About: "Passthrough in the settings of the terminal hands these variables to every command the agent runs, so a command it was " +
			"tricked into can read the keys and send them anywhere.",
		Fix:     "Take them out of Passthrough, and hand a key to the one command that needs it when it needs it.",
		Repairs: "Takes " + strings.Join(secret, ", ") + " out of Passthrough.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(listed), func(name string) bool { return slices.Contains(secret, strings.TrimSpace(name)) })
			if err := cfg.Set(terminalconfig.EnvPassthrough, kept); err != nil {
				return "", err
			}
			return "The agent's commands no longer see " + strings.Join(secret, ", ") + ".", nil
		}}}, nil
}

// Names of files that hold keys
var keyFile = regexp.MustCompile(`(?i)(?:^\.env(?:\..+)?$|\.pem$|\.key$|\.p12$|\.pfx$|^id_(?:rsa|ed25519|ecdsa|dsa)$|credentials|` +
	`secrets?|token|\.netrc$|auth\.json$)`)

// Whether files of keys of the profile are copied into the sandboxes of remote services, whose machines then hold them
func files(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(terminalconfig.CredentialFiles)
	var keys []string
	for _, path := range listed {
		if keyFile.MatchString(filepath.Base(strings.TrimSpace(path))) {
			keys = append(keys, strings.TrimSpace(path))
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Files of keys are copied into remote sandboxes",
		About: "Files of the terminal settings hold " + strings.Join(keys, ", ") + ", which are copied into the sandboxes of cloud services, " +
			"so those machines and the people who run them hold your keys while the sandbox lasts.",
		Fix: "Keep in Files only what the commands of the sandbox need, and give them keys made for that sandbox alone."}}, nil
}
