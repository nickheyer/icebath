// Package cli registers the icebath vault subcommands.
package cli

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	v := vaultCLI{service: vaultv1connect.NewVaultServiceClient(conn)}
	root := &cobra.Command{Use: "vault", GroupID: cli.GroupSecrets, Short: "Manage accounts and cards for agent autofill",
		Long: "The autofill vault keeps accounts, cards and addresses that the agent may fill into web pages for you. The vault is encrypted " +
			"on this computer, and the agent never sees a password. The vault can also read accounts from 1Password or Bitwarden. With no " +
			"subcommand, vault lists its items.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return v.list(cmd) }}
	key := &cobra.Command{Use: "key", Short: "Show vault key storage",
		Long: "Shows whether the vault key is stored in vault.key or the system keychain.", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return v.key(cmd) }}
	key.AddCommand(v.move())
	root.AddCommand(v.add(), &cobra.Command{Use: "list", Short: "List vault items",
		Long: "Lists item handles, types, and websites. Passwords and card numbers are hidden.", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return v.list(cmd) }}, v.change(), v.remove(), v.managers(), v.turn(true), v.turn(false),
		v.unlock(), v.lock(), key)
	return []*cobra.Command{root}
}

type vaultCLI struct {
	service vaultv1connect.VaultServiceClient
}

// shown prints FailedPrecondition errors cleanly and passes other errors through.
func shown(c *cli.Console, err error) error {
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeFailedPrecondition {
		c.Say("✗ "+failure.Message(), cli.Red)
		return nil
	}
	return err
}

// kindWord returns the display noun for an item kind.
func kindWord(kind string) string {
	switch kind {
	case "login":
		return "account"
	case "payment":
		return "payment card"
	}
	return kind
}

// fieldPrompt returns the capitalized prompt label for a field key.
func fieldPrompt(key string) string {
	return strs.Capital(vault.FieldName(key))
}

// ask prompts for input, exiting with status 1 on EOF.
func (v vaultCLI) ask(c *cli.Console, prompt string, hidden bool) (string, error) {
	read := c.Input
	if hidden {
		read = c.Secret
	}
	value, ok := read(prompt)
	if !ok {
		return "", cli.Exit(1)
	}
	if hidden {
		return value, nil
	}
	return strings.TrimSpace(value), nil
}

// insist repeatedly prompts until a non-empty value is entered.
func (v vaultCLI) insist(c *cli.Console, prompt string, hidden bool) (string, error) {
	for {
		value, err := v.ask(c, prompt, hidden)
		if err != nil || value != "" {
			return value, err
		}
	}
}

func (v vaultCLI) add() *cobra.Command {
	var kind string
	command := &cobra.Command{Use: "add", Short: "Save an account, card or address",
		Long:    "Saves an account, card or address in the vault. The password is encrypted, and the agent never sees it.",
		Example: "  icebath vault add --kind login",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			c.Say("Add an item to the vault", cli.Bold)
			c.Say("Passwords are stored encrypted and never exposed to the agent. The agent sees your sign-in identifier (such as email) to fill "+
				"forms.", cli.Dim)
			kind = strings.ToLower(strings.TrimSpace(kind))
			for !slices.Contains(vault.Kinds, kind) {
				typed, err := v.ask(c, "Kind of item: login for an account, payment or address [login]: ", false)
				if err != nil {
					return err
				}
				if kind = strings.ToLower(typed); kind == "" {
					kind = "login"
				}
				if !slices.Contains(vault.Kinds, kind) {
					c.Say(fmt.Sprintf("✗ “%s” is not login (an account), payment or address.", kind), cli.Red)
					kind = ""
				}
			}
			label, err := v.insist(c, "Name, such as GitHub work account: ", false)
			if err != nil {
				return err
			}
			values := map[string]string{}
			var origin string
			if kind == "login" {
				if origin, err = v.insist(c, "Site address, such as https://github.com: ", false); err != nil {
					return err
				}
				idType := ""
				for !slices.Contains(vault.IdentifierTypes, idType) {
					typed, err := v.ask(c, "You sign in with your email, phone or username [email]: ", false)
					if err != nil {
						return err
					}
					if idType = strings.ToLower(typed); idType == "" {
						idType = "email"
					}
				}
				values["identifier_type"] = idType
				if values["identifier"], err = v.insist(c, strs.Capital(idType)+": ", false); err != nil {
					return err
				}
				if values["password"], err = v.insist(c, "Password, hidden as you type: ", true); err != nil {
					return err
				}
				c.Say("Enter the base32 setup key or otpauth://totp URI (input is hidden).",
					cli.Dim)
				if values["otp_secret"], err = v.ask(c, "Authenticator key, or press enter to skip: ", true); err != nil {
					return err
				}
			} else {
				if origin, err = v.insist(c, "Site address where it may be filled, such as https://shop.example.com: ", false); err != nil {
					return err
				}
				if kind == "payment" {
					c.Say("Card details are only filled on that site; secret inputs are hidden.", cli.Dim)
				} else {
					c.Say("Address details are only filled on that site.", cli.Dim)
				}
				for _, field := range vault.KindFields(kind) {
					prompt := fieldPrompt(field.Key)
					if !field.Required {
						prompt += ", or press enter to skip"
					}
					prompt += ": "
					value, err := v.ask(c, prompt, field.Secret)
					for err == nil && field.Required && strings.TrimSpace(value) == "" {
						value, err = v.ask(c, prompt, field.Secret)
					}
					if err != nil {
						return err
					}
					values[field.Key] = strings.TrimSpace(value)
				}
			}
			added, err := v.service.Add(cmd.Context(), &vaultv1.AddRequest{Kind: kind, Label: label, Origin: origin, Values: values})
			if err != nil {
				return shown(c, err)
			}
			item := added.GetItem()
			line := fmt.Sprintf("%s Saved %s, a %s, as %s", c.Tick(), item.GetLabel(), kindWord(item.GetKind()), c.Paint(item.GetHandle(), cli.Bold))
			if origin := item.GetOrigin(); origin != "" {
				line += " for " + origin
			}
			c.Say(line + ".")
			return nil
		}}
	command.Flags().StringVar(&kind, "kind", "", "What to save: login for an account, payment or address")
	return command
}

func (v vaultCLI) list(cmd *cobra.Command) error {
	c := cli.NewConsole(cmd)
	listed, err := v.service.List(cmd.Context(), &vaultv1.ListRequest{})
	if err != nil {
		return shown(c, err)
	}
	if len(listed.GetItems()) == 0 && len(listed.GetLocked()) == 0 {
		c.Say("The vault is empty. Add an account, card or address with icebath vault add, or let the agent ask you on the page.", cli.Dim)
		return nil
	}
	if items := listed.GetItems(); len(items) > 0 {
		c.Say(strs.Count(len(items), "item")+" in the vault", cli.Bold)
		var rows [][]string
		for _, item := range items {
			kind := kindWord(item.GetKind())
			rows = append(rows, []string{c.Paint(item.GetHandle(), cli.Bold), item.GetSource(), strs.Capital(kind), item.GetLabel(),
				item.GetIdentifier(), item.GetOrigin()})
		}
		c.Table([]string{"Handle", "Source", "Kind", "Name", "Identifier", "Site"}, rows)
		c.Say("Passwords are never shown. The agent refers to an item by its handle, and icebath fills in the password.", cli.Dim)
	}
	for _, name := range listed.GetLocked() {
		c.Say(c.Paint(name, cli.Yellow) + " is enabled but locked. Unlock it when needed for sign-in.")
	}
	return nil
}

func (v vaultCLI) remove() *cobra.Command {
	return &cobra.Command{Use: "remove <handle>", Aliases: []string{"rm"}, Short: "Remove an item from the vault",
		Long: "Removes the item with this handle permanently. vault list shows each item's handle.", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			removed, err := v.service.Remove(cmd.Context(), &vaultv1.RemoveRequest{Handle: args[0]})
			if err != nil {
				return shown(c, err)
			}
			if removed.GetRemoved() {
				c.Say(c.Tick() + " Removed " + args[0] + " from the vault.")
			} else {
				c.Say(fmt.Sprintf("✗ No vault item found with handle %q. Run icebath vault list to see handles.", args[0]), cli.Red)
			}
			return nil
		}}
}

// fieldNames maps friendly CLI field aliases to internal field keys.
var fieldNames = sync.OnceValue(func() map[string]string { return map[string]string{"name": "label", "site": "origin"} })

func (v vaultCLI) change() *cobra.Command {
	return &cobra.Command{Use: "change <handle> <field>", Short: "Change one item field",
		Long: "Prompts for a new value for one field (secret inputs are hidden). Fields: name, site, " +
			"identifier_type, identifier, password, otp_secret, card_number, cardholder_name, exp_month, exp_year, cvc, " +
			"billing_postal_code, address_line1, address_line2, city, state, postal_code, or country. Submit an empty value to clear an " +
			"optional field.",
		Example: "  icebath vault change vault_0123456789ab password",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			handle, field := args[0], strings.ToLower(args[1])
			if named, ok := fieldNames()[field]; ok {
				field = named
			}
			listed, err := v.service.Item(cmd.Context(), &vaultv1.ItemRequest{Handle: handle})
			if err != nil {
				return shown(c, err)
			}
			secret := false
			for _, value := range listed.GetValues() {
				if value.GetField().GetKey() == field {
					secret = value.GetField().GetSecret()
				}
			}
			prompt := "New " + map[string]string{"label": "name", "origin": "site"}[field]
			if prompt == "New " {
				prompt += vault.FieldName(field)
			}
			if secret {
				prompt += ", hidden as you type"
			}
			value, err := v.ask(c, prompt+": ", secret)
			if err != nil {
				return err
			}
			changed, err := v.service.Change(cmd.Context(), &vaultv1.ChangeRequest{Handle: handle, Field: field, Value: value})
			if err != nil {
				return shown(c, err)
			}
			c.Say(c.Tick() + " Changed " + strings.TrimPrefix(prompt, "New ") + " of " + changed.GetItem().GetLabel() + ".")
			return nil
		}}
}

// managerWords formats the status of a password manager for CLI output.
func managerWords(c *cli.Console, source *vaultv1.Source) string {
	switch {
	case source.GetState() == "on" && source.GetLocked():
		return c.Paint("In use", cli.Green) + ", locked. Unlock when needed for sign-in."
	case source.GetState() == "on":
		return c.Paint("In use", cli.Green)
	case source.GetState() == "off":
		return c.Paint("Off", cli.Dim)
	case source.GetMissing() != "":
		return c.Paint("Unavailable", cli.Dim) + ". " + source.GetMissing()
	}
	return c.Paint("Not installed", cli.Dim)
}

func (v vaultCLI) managers() *cobra.Command {
	return &cobra.Command{Use: "managers", Aliases: []string{"sources"}, Short: "List supported password managers and their status",
		Long: "Lists supported password managers (such as 1Password and Bitwarden) and their status. Installed managers are enabled by default " +
			"unless disabled.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			listed, err := v.service.List(cmd.Context(), &vaultv1.ListRequest{})
			if err != nil {
				return shown(c, err)
			}
			width := 0
			for _, source := range listed.GetSources() {
				width = max(width, cli.Width(source.GetDisplayName()))
			}
			for _, source := range listed.GetSources() {
				c.Say("  " + cli.Pad(source.GetDisplayName(), width) + "  " + managerWords(c, source))
			}
			c.Say("Enable or disable a manager with icebath vault on/off <name>: "+names(listed.GetSources())+".", cli.Dim)
			return nil
		}}
}

// names joins password manager identifiers with commas.
func names(sources []*vaultv1.Source) string {
	var out []string
	for _, source := range sources {
		out = append(out, source.GetName())
	}
	return strings.Join(out, ", ")
}

// turn builds the "on" or "off" subcommand for enabling or disabling a password manager.
func (v vaultCLI) turn(on bool) *cobra.Command {
	use, short := "on <manager>", "Let the agent use a password manager's accounts"
	if !on {
		use, short = "off <manager>", "Stop the agent from using a password manager's accounts"
	}
	return &cobra.Command{Use: use, Short: short, Example: "  icebath vault " + strings.Fields(use)[0] + " bitwarden", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			set, err := v.service.SetSource(cmd.Context(), &vaultv1.SetSourceRequest{Name: args[0], On: on})
			if err != nil {
				return shown(c, err)
			}
			if on {
				c.Say(c.Tick() + " " + set.GetDisplayName() + " is now In use.")
			} else {
				c.Say(c.Tick() + " " + set.GetDisplayName() + " is now Off.")
			}
			return nil
		}}
}

func (v vaultCLI) unlock() *cobra.Command {
	return &cobra.Command{Use: "unlock <manager>", Short: "Unlock a password manager with its master password",
		Long: "Prompts for the master password (hidden) and caches the unlock in memory on the connected server until idle. For a local app server, " +
			"use /vault in the app.",
		Example: "  icebath vault unlock bitwarden",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			// Unlock tokens live in the server's memory, so standalone CLI commands cannot persist them.
			if cli.OwnServer(cmd.Context()) {
				return c.Fail("✗ No connected server; a standalone command cannot retain an unlock token. Unlock " + args[0] +
					" in the app with /vault, or connect with icebath connect first.")
			}
			if !c.Interactive() {
				return c.Fail("✗ There is no terminal to type the master password in.")
			}
			master, err := v.ask(c, "Master password, hidden as you type: ", true)
			if err != nil {
				return err
			}
			if _, err := v.service.Unlock(cmd.Context(), &vaultv1.UnlockRequest{Name: args[0], MasterPassword: master}); err != nil {
				return shown(c, err)
			}
			c.Say(c.Tick() + " " + v.title(cmd, args[0]) + " is unlocked until idle timeout.")
			return nil
		}}
}

// title returns the display name for manager name, falling back to name on error.
func (v vaultCLI) title(cmd *cobra.Command, name string) string {
	listed, err := v.service.List(cmd.Context(), &vaultv1.ListRequest{Bare: true})
	if err != nil {
		return name
	}
	for _, source := range listed.GetSources() {
		if source.GetName() == name {
			return cmp.Or(source.GetDisplayName(), name)
		}
	}
	return name
}

func (v vaultCLI) lock() *cobra.Command {
	return &cobra.Command{Use: "lock [manager]", Short: "Lock one or all password managers",
		Long: "Locks the selected password manager on the connected server, or all managers if none is named. Future sign-ins require unlocking again. For a local app server, use /vault in the app.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			// Standalone CLI commands have no persistent server unlock state.
			if cli.OwnServer(cmd.Context()) {
				return c.Fail("✗ No connected server to lock. Use /vault in the app, or connect to a server with icebath connect first.")
			}
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			if _, err := v.service.Lock(cmd.Context(), &vaultv1.LockRequest{Name: name}); err != nil {
				return shown(c, err)
			}
			if name == "" {
				c.Say(c.Tick() + " Every password manager is locked.")
			} else {
				c.Say(c.Tick() + " " + v.title(cmd, name) + " is locked.")
			}
			return nil
		}}
}

func (v vaultCLI) key(cmd *cobra.Command) error {
	c := cli.NewConsole(cmd)
	listed, err := v.service.List(cmd.Context(), &vaultv1.ListRequest{})
	if err != nil {
		return shown(c, err)
	}
	key := listed.GetKey()
	switch key.GetStorage() {
	case "file":
		c.Say("The vault key is in the file " + c.Paint(key.GetPath(), cli.Bold) + ", next to the encrypted vault. Only you can read it.")
	case "keychain":
		c.Say(fmt.Sprintf("The vault key is in the keychain, under %q for %q.", key.GetService(), key.GetAccount()))
	case "none":
		place := "a file"
		if key.GetConfigured() == "keychain" {
			place = "the keychain"
		}
		c.Say("There is no vault key yet. icebath creates the key in " + place + " when you save the first item.")
	}
	c.Say("icebath vault key move --to keychain or --to file moves it.", cli.Dim)
	c.Say("System keychain: " + key.GetKeychain())
	return nil
}

func (v vaultCLI) move() *cobra.Command {
	var to string
	command := &cobra.Command{Use: "move", Aliases: []string{"migrate"}, Short: "Move the vault key to the keychain or a file",
		Long: "Moves the vault encryption key between the system keychain and vault.key, verifying decryption before removing the old copy. " +
			"If no key exists yet, sets where it will be created.",
		Example: "  icebath vault key move --to keychain",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			if to != "keychain" && to != "file" {
				return fmt.Errorf("--to takes keychain or file, not “%s”.", to)
			}
			key, err := v.service.MoveKey(cmd.Context(), &vaultv1.MoveKeyRequest{To: to})
			if err != nil {
				return shown(c, err)
			}
			switch {
			case key.GetStorage() == "none":
				place := "the file vault.key"
				if to == "keychain" {
					place = "the keychain"
				}
				c.Say("There is no vault key yet. icebath creates the key in " + place + " when you save the first item.")
			case to == "keychain":
				c.Say(c.Tick() + " The vault key is now in " + key.GetKeychain() + ". vault.key was deleted once the copy in the keychain opened the vault.")
				c.Say("Backups of this profile now hold the encrypted vault without its key. Before you move the profile to another computer, run "+
					"icebath vault key move --to file.", cli.Dim)
			default:
				c.Say(c.Tick() + " The vault key is now in " + key.GetPath() + ", which only you can read.")
				if left := key.GetKeychainLeft(); left != "" {
					c.Say(c.Paint("⚠ Could not remove the keychain copy ("+left+") yet.", cli.Yellow) + " Run this command again when the " +
						"keychain can be reached.")
				} else {
					c.Say("The keychain entry was removed.")
				}
			}
			return nil
		}}
	command.Flags().StringVar(&to, "to", "", "Where to keep the key: keychain or file")
	command.MarkFlagRequired("to")
	return command
}
