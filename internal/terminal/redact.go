package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Output of a command run for the profile as the model or a notice gets it: the values held for the profile always taken out, its secrets
// masked when the profile hides them, or always when forced, the values of secret assignments too when the command dumps the environment
// or prints a file that holds secrets. Any other output is read as code, so the fixtures of the source it prints stay as written
func Redact(cfg *config.Config, output, command string, force bool) string {
	return redact.Command(cfg.Profile(), output, command, masking(cfg, force), secretFile(cfg))
}

// Command line as a result or a notice names it: the values held for the profile always taken out, its secrets masked when the profile
// hides them, or always when forced, the values of its secret assignments included
func RedactCommand(cfg *config.Config, command string, force bool) string {
	return redact.Text(cfg.Profile(), command, masking(cfg, force))
}

// Text of a failure a call reports, the secrets it quotes masked whatever the profile says: the values held for any profile, every
// credential shape and the values of secret assignments
func RedactError(text string) string {
	return redact.Text("", text, redact.Mode{Force: true})
}

// Text with what is personal in it masked whatever the profile says, such as advice of other models a person or a model reads: email
// addresses, phone numbers, the values held for the profile and every secret, a bearer credential too. Masking that fails gives the marker
// saying so, never the text
func RedactPersonal(cfg *config.Config, text string) string {
	return redact.Egress(cfg.Profile(), redact.Personal(text), false, false)
}

// Reply of the model as the session keeps it: the values held for the profile always masked, its secrets when the profile hides them,
// phone numbers unless the profile shows them in replies and chat messages
func RedactReply(cfg *config.Config, text string) string {
	if text == "" {
		return text
	}
	m := redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets), Phones: !cfg.GetBool(toolsconfig.RedactPhones)}
	return redact.Text(cfg.Profile(), text, m)
}

// Text sent to a chat app: the values held for the profile and every secret masked whatever the profile says, a bearer credential too,
// phone numbers unless the profile shows them in replies and chat messages. Masking that fails sends the marker saying so, never the text
func RedactChat(cfg *config.Config, text string) string {
	if text == "" {
		return text
	}
	return chatScrub(cfg)(text)
}

// Reply streamed to a chat app, masked as RedactChat masks it as far as it is settled, and where its settled part ends: text past that end
// could still be, or still complete, a secret, so no frame shows it. scrubbed is what the call before gave for the same message, so only
// what settled since is masked again, and done settles all of it
func ChatSettled(cfg *config.Config, text, scrubbed string, done bool) (string, int) {
	return redact.Settled(text, scrubbed, done, chatScrub(cfg))
}

// Scrub of text sent to a chat app for the profile, its settings read once, as a streamed reply runs it many times for each frame
func chatScrub(cfg *config.Config) func(text string) string {
	profile, phones := cfg.Profile(), !cfg.GetBool(toolsconfig.RedactPhones)
	return func(text string) string {
		return redact.Egress(profile, text, false, phones)
	}
}

// Mode of a scrub for the profile: off when the profile hides no secrets, unless forced, which masks them whatever it says and masks the
// user:password pairs of NAME= values and //host paths too
func masking(cfg *config.Config, force bool) redact.Mode {
	if force {
		return redact.Mode{Force: true}
	}
	return redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets)}
}

// Whether a path a command prints holds secrets: a project env file, a shell startup file, a credential store such as .netrc or
// .aws/credentials, or icebath's own config.yaml, one in a .icebath folder or in the profile's or the settings' folder
func secretFile(cfg *config.Config) func(path string) bool {
	roots := []string{fsx.Written(cfg.ProfileDir(cfg.Profile())), fsx.Written(cfg.Dir())}
	under := func(path, root string) bool { return fsx.Within(fsx.Written(path), root) }
	return func(path string) bool {
		return redact.SecretFile(path, roots, under)
	}
}
