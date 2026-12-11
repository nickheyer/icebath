package config

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Credentials is a Registrant through which a plugin declares the credentials it keeps outside its settings: the .env variables that
// hold its keys and the details that go with them, the files in the profile folder it writes credentials to, where other applications
// keep credentials for its service in a person's home folder, and what the keys and tokens of its service look like. It adds no
// settings. Core lists, routes, masks and withholds what plugins declare here and names none of it itself.
type Credentials struct {
	Variables []CredentialVariable
	Files     []CredentialFile
	// Home lists where other applications keep credentials for the plugin's service in a person's home folder, such as the sign-in file
	// of the service's own command-line tool, as slash-separated paths relative to that home. Commands, sandboxes, file tools, chats,
	// exports and backups never get them, and a folder's whole tree is withheld.
	Home []string
	// Shapes lists what the keys and tokens of the plugin's service look like, so one is masked wherever it shows up, whether or not
	// a profile holds it: in command output, logs, files the agent reads and text sent out.
	Shapes []CredentialShape
}

// CredentialShape is what one kind of key or token of a plugin's service looks like. It sets one of Pattern, Address and Mask.
type CredentialShape struct {
	// Pattern is a regular expression in Go syntax that matches one whole key. It starts with at least two fixed characters, the key's
	// prefix, which also labels a masked key in a file the agent reads, and it captures no group.
	Pattern string
	// Glued masks a key Pattern describes even where it directly follows - or _ in a longer name, for a prefix no ordinary name
	// contains.
	Glued bool
	// Address is a regular expression for a URL that is itself a credential, such as an incoming webhook address. Its first group is
	// the part that stays readable and its second the secret that ends it. Letter case is ignored.
	Address string
	// Mask is for a key no fixed prefix marks, such as an account number, a colon and a secret. It returns text with every such key
	// replaced by with(key), or by a mask of its own that keeps the parts that are no secret, and returns text that holds none as it
	// is. It runs on every text that is masked, so it gives up early on text that cannot hold a key.
	Mask func(text string, with func(string) string) string
	// Title names what Mask finds where the patterns in force are listed.
	Title string
	// Loose is set for a Mask whose keys an ordinary labelled value can look like, so they are looked for only once headers,
	// assignments and other labelled values are masked.
	Loose bool
	// Begins reports, for a Mask, whether the end of a text that is still arriving may be the start of such a key, so a streamed
	// reply holds it back until the key is whole. Most shapes need none: a stream also tries likely continuations on Mask itself.
	Begins func(tail string) bool
	// Opens lists, for a Mask, the fixed runs that start such a key even in the middle of a word, which a streamed reply holds back
	// from their first character.
	Opens []string
}

// CredentialVariable is a .env variable holding a plugin's key or a detail that goes with it, such as its project or address. A
// declared variable is a .env variable whatever its name, so writing it goes to the keys file and tells the credential hooks.
type CredentialVariable struct {
	Name string
	// Title names the service when config show lists the variable among the profile's keys, or is empty to leave it out of that list.
	Title string
}

// CredentialFile is a file or folder in the profile folder holding credentials a plugin writes. Commands, sandboxes, file tools and
// chats never get it, and profile exports, copies without credentials and distributions leave it alone.
type CredentialFile struct {
	// Path is slash-separated and relative to the profile folder.
	Path string
	// Mountable lets a skill that lists the file among its credential files mount it into its sandbox, for a file only that skill's own
	// scripts write and read. File tools still never read it.
	Mountable bool
}

// Sections returns no sections, because a credentials declaration adds no settings.
func (Credentials) Sections(*Config) []Section { return nil }

// Prefixes returns no prefixes, so single-key setting lookups skip the declaration.
func (Credentials) Prefixes() []string { return nil }

// credentials returns every registered credentials declaration in registration order.
func (c *Config) credentials() []Credentials {
	var out []Credentials
	for _, registrant := range c.indexedSnapshot().registrants {
		if held, ok := registrant.(Credentials); ok {
			out = append(out, held)
		}
	}
	return out
}

// CredentialVariables returns the credential variables plugins declare, in registration order. The first declaration of a name wins.
func (c *Config) CredentialVariables() []CredentialVariable {
	var out []CredentialVariable
	for _, held := range c.credentials() {
		for _, variable := range held.Variables {
			name := strings.TrimSpace(variable.Name)
			if name != "" && !slices.ContainsFunc(out, func(kept CredentialVariable) bool { return kept.Name == name }) {
				variable.Name = name
				out = append(out, variable)
			}
		}
	}
	return out
}

// CredentialNames returns the names of the credential variables plugins declare.
func (c *Config) CredentialNames() []string {
	variables := c.CredentialVariables()
	names := make([]string, len(variables))
	for i, variable := range variables {
		names[i] = variable.Name
	}
	return names
}

// CredentialFiles returns the credential files plugins declare, in registration order. A path declared twice is mountable when any
// declaration says so.
func (c *Config) CredentialFiles() []CredentialFile {
	var out []CredentialFile
	for _, held := range c.credentials() {
		for _, file := range held.Files {
			file.Path = strings.Trim(strings.TrimSpace(file.Path), "/")
			if file.Path == "" {
				continue
			}
			if i := slices.IndexFunc(out, func(kept CredentialFile) bool { return kept.Path == file.Path }); i >= 0 {
				out[i].Mountable = out[i].Mountable || file.Mountable
				continue
			}
			out = append(out, file)
		}
	}
	return out
}

// CredentialShapes returns what the keys and tokens of the services plugins speak to look like, in registration order, for the
// masker. A pattern or an address declared twice counts once, a pattern glued when any declaration says so.
func (c *Config) CredentialShapes() []redact.Shape {
	var out []redact.Shape
	for _, held := range c.credentials() {
		for _, shape := range held.Shapes {
			expr, address := strings.TrimSpace(shape.Pattern), strings.TrimSpace(shape.Address)
			switch {
			case shape.Mask != nil:
				out = append(out, redact.Shape{Mask: shape.Mask, Title: shape.Title, Loose: shape.Loose, Begins: shape.Begins, Opens: shape.Opens})
			case address != "":
				if !slices.ContainsFunc(out, func(kept redact.Shape) bool { return kept.Address == address }) {
					out = append(out, redact.Shape{Address: address})
				}
			case expr != "":
				if i := slices.IndexFunc(out, func(kept redact.Shape) bool { return kept.Mask == nil && kept.Expr == expr }); i >= 0 {
					out[i].Glued = out[i].Glued || shape.Glued
					continue
				}
				out = append(out, redact.Shape{Expr: expr, Glued: shape.Glued})
			}
		}
	}
	return out
}
