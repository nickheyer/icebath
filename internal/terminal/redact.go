package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Redact masks profile values and secrets in command output unless redaction is disabled and force is false.
// Secret assignments are masked for environment dumps and known secret files; other output is treated as code.
func Redact(cfg *config.Config, output, command string, force bool) string {
	return redact.Command(cfg.Profile(), output, command, masking(cfg, force), secretFile(cfg))
}

// RedactCommand masks profile values and secrets in a command string unless redaction is disabled and force is false.
func RedactCommand(cfg *config.Config, command string, force bool) string {
	return redact.Text(cfg.Profile(), command, masking(cfg, force))
}

// RedactError masks all profile values, credential patterns, and secret assignments in error text.
func RedactError(text string) string {
	return redact.Text("", text, redact.Mode{Force: true})
}

// RedactPersonal masks email addresses, phone numbers, profile values, secrets, and bearer tokens regardless of profile settings.
func RedactPersonal(cfg *config.Config, text string) string {
	return redact.Egress(cfg.Profile(), redact.Personal(text), false, false)
}

// RedactReply masks profile values and secrets in a model reply according to profile settings.
func RedactReply(cfg *config.Config, text string) string {
	if text == "" {
		return text
	}
	m := redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets), Phones: !cfg.GetBool(toolsconfig.RedactPhones)}
	return redact.Text(cfg.Profile(), text, m)
}

// RedactChat masks profile values, secrets, bearer tokens, and optionally phone numbers in chat output.
func RedactChat(cfg *config.Config, text string) string {
	if text == "" {
		return text
	}
	return chatScrub(cfg)(text)
}

// ChatSettled masks the finalized prefix of a streamed chat reply and returns the masked delta and finalized byte index.
// Incomplete trailing text is buffered until done is true.
func ChatSettled(cfg *config.Config, text, scrubbed string, done bool) (string, int) {
	return redact.Settled(text, scrubbed, done, chatScrub(cfg))
}

// chatScrub returns a masking function for chat output using the profile's current settings.
func chatScrub(cfg *config.Config) func(text string) string {
	profile, phones := cfg.Profile(), !cfg.GetBool(toolsconfig.RedactPhones)
	return func(text string) string {
		return redact.Egress(profile, text, false, phones)
	}
}

// masking returns the redaction mode for the profile, or forced redaction when force is true.
func masking(cfg *config.Config, force bool) redact.Mode {
	if force {
		return redact.Mode{Force: true}
	}
	return redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets)}
}

// secretFile reports whether path refers to a file storing secrets, such as .env, .netrc, .aws/credentials, icebath config.yaml, or any
// credential location core and the plugins know (config.Secrets).
func secretFile(cfg *config.Config) func(path string) bool {
	roots := []string{fsx.Written(cfg.ProfileDir(cfg.Profile())), fsx.Written(cfg.Dir())}
	under := func(path, root string) bool { return fsx.Within(fsx.Written(path), root) }
	secrets := cfg.Secrets()
	return func(path string) bool {
		return redact.SecretFile(path, roots, under) || secrets.Marked(path)
	}
}
