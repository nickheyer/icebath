// Password managers the code of the extensions of a profile brings, which the autofill vault reads website accounts from beside its own
// store as it reads those of icebath's own, the agent only ever seeing their handles. Being trusted with every account of a person, they
// are taken only from an extension the catalog lists as official or verified. They are listed from the extensions running for the profile,
// so listing starts nothing, and a call of one starts its extension again when it stopped
package logins

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the password managers of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.PasswordManager{})

// Longest a call of a password manager may take, an unlock among them
const limit = 30 * time.Second

// Place of the sections of the password managers of extensions among those of the vault, after icebath's own
const order = 300

// Names a password manager goes by, as the vault takes them for its settings and the start of its handles
var word = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

type managers struct {
	host *extensions.Extensions
}

func Register(registry *vault.Registry, cfg *config.Config, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "password manager", Spec: &protocolv1.PasswordManager{}, Grant: "logins",
		Trust: "Is a password manager of the autofill vault: hands icebath the website accounts it holds, their passwords and one time codes, to fill " +
			"into web pages for the agent.", Vetted: true, Private: true}}})
	m := managers{host: kinds.Host()}
	registry.Register(m)
	cfg.Register(sections{managers: m})
}

// No manager is fixed, every one comes and goes with its extension
func (managers) Backends() []vault.Backend { return nil }

// One password manager an extension registered, with the extension and the name it goes by
type offer struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.PasswordManager
	name      string
}

// Managers the extensions running for the profile registered, in the order of their extensions' names, a name once
func (m managers) offered(profile string) []offer {
	var out []offer
	taken := map[string]bool{}
	for _, guest := range m.host.Running(profile) {
		for _, item := range extensions.Specs[protocolv1.PasswordManager](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !word.MatchString(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, offer{extension: guest.Extension(), key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

func (m managers) Live(profile string) []vault.Backend {
	var out []vault.Backend
	for _, o := range m.offered(profile) {
		needs := o.spec.GetNeeds()
		out = append(out, vault.Backend{Name: o.name, Title: cmp.Or(o.spec.GetTitle(), o.name),
			Installed: func(cfg *config.Config) bool { return extensions.Unset(cfg, needs) == "" },
			Open: func(cfg *config.Config) vault.Manager {
				return manager{host: m.host, config: cfg, extension: o.extension.Name, key: o.key, spec: o.spec}
			}})
	}
	return out
}

// A password manager of an extension for one profile. It names its extension rather than holding its code, so every call reaches the code
// that runs now
type manager struct {
	host      *extensions.Extensions
	config    *config.Config
	extension string
	key       string
	spec      *protocolv1.PasswordManager
}

// Asks the extension's manager one thing, its code started again when it stopped
func (m manager) call(ctx context.Context, request, result proto.Message) error {
	guest, err := m.host.Up(m.config, m.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, m.key, request, result, limit)
}

func (m manager) Ready() bool { return !m.spec.GetUnlocks() }

func (m manager) Unlock(ctx context.Context, master string) (string, error) {
	if !m.spec.GetUnlocks() {
		return "", nil
	}
	var unlocked protocolv1.LoginsUnlocked
	if err := m.call(ctx, &protocolv1.LoginsUnlock{Master: master}, &unlocked); err != nil {
		return "", err
	}
	return unlocked.GetSession(), nil
}

func (m manager) Items(ctx context.Context, session string) ([]vault.Item, error) {
	var listed protocolv1.LoginsList
	if err := m.call(ctx, &protocolv1.LoginsItems{Session: session}, &listed); err != nil {
		return nil, err
	}
	if listed.GetLocked() {
		return nil, vault.ErrLocked
	}
	var out []vault.Item
	for _, login := range listed.GetItems() {
		if item, ok := vault.Site(login.GetId(), login.GetTitle(), login.GetCreated(), login.GetUsername(), login.GetUrls()); ok {
			item.OTP = login.GetOtp()
			out = append(out, item)
		}
	}
	return out, nil
}

func (m manager) Password(ctx context.Context, session, id string) (string, error) {
	var secret protocolv1.LoginsSecret
	if err := m.call(ctx, &protocolv1.LoginsPassword{Session: session, Id: id}, &secret); err != nil {
		return "", err
	}
	switch {
	case secret.GetLocked():
		return "", vault.ErrLocked
	case secret.GetNone() || secret.GetValue() == "":
		return "", errors.New("That account keeps no password.")
	}
	return secret.GetValue(), nil
}

func (m manager) OTP(ctx context.Context, session, id string) (string, bool) {
	var secret protocolv1.LoginsSecret
	if m.call(ctx, &protocolv1.LoginsCode{Session: session, Id: id}, &secret) != nil || secret.GetLocked() || secret.GetNone() {
		return "", false
	}
	return vault.Code(secret.GetValue())
}

// Sections of the password managers the running extensions of a profile bring, each with whether the vault reads it
type sections struct {
	managers managers
}

func (sections) Prefixes() []string {
	return []string{vaultconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, o := range s.managers.offered(values.Profile()) {
		title := cmp.Or(o.spec.GetTitle(), o.name)
		out = append(out, config.Section{Key: vaultconfig.Key + "." + o.name, Parent: vaultconfig.Key, Title: title,
			About: cmp.Or(o.spec.GetAbout(), "Website accounts from the extension "+o.extension.Title()), Order: order,
			Settings: []config.Setting{{Key: vaultconfig.Of(o.name, vaultconfig.Enabled), Title: "Accounts",
				About: fmt.Sprintf("Offer website accounts from %s while the extension that brings it runs.", title), Default: true, Custom: true}}})
	}
	return out
}
