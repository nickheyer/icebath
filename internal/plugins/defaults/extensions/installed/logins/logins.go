// Package logins registers password managers from verified extensions in the autofill vault, exposing only handles to the agent.
package logins

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

// kind identifies the PasswordManager extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.PasswordManager{}) })

// limit caps how long password manager extension calls may take.
const limit = 30 * time.Second

// order places extension password manager sections after built-in vault sections.
const order = 300

// word validates extension password manager identifiers, compiled on first use.
var word = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z][a-z0-9_]*$`) })

type managers struct {
	host *extensions.Extensions
}

func Register(registry *vault.Registry, cfg *config.Config, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "password manager", Spec: &protocolv1.PasswordManager{}, Grant: "logins",
		Trust: "Acts as an autofill vault password manager, supplying website passwords and one-time codes to fill web pages.", Vetted: true, Private: true}}})
	m := managers{host: kinds.Host()}
	registry.Register(m)
	cfg.Register(sections{managers: m})
}

// Backends returns nil because extension password managers are loaded dynamically via Live.
func (managers) Backends() []vault.Backend { return nil }

// offer describes a password manager registered by an extension.
type offer struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.PasswordManager
	name      string
}

// offered returns valid password managers from running extensions.
func (m managers) offered(profile string) []offer {
	var out []offer
	taken := map[string]bool{}
	names := word()
	for _, guest := range m.host.Running(profile) {
		for _, item := range extensions.Specs[protocolv1.PasswordManager](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !names.MatchString(name) || taken[name] {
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

// manager delegates vault operations to a running extension by name.
type manager struct {
	host      *extensions.Extensions
	config    *config.Config
	extension string
	key       string
	spec      *protocolv1.PasswordManager
}

// call invokes the extension password manager, restarting it if stopped.
func (m manager) call(ctx context.Context, request, result proto.Message) error {
	guest, err := m.host.Up(m.config, m.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), m.key, request, result, limit)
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
		return "", errors.New("Account does not have a password.")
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

// Fill opens the extension's fill window for one fill when it declares one, and returns the function that closes it. A manager that holds
// no window returns a nil end, so the fill reads directly.
func (m manager) Fill(ctx context.Context, session string) (func(ctx context.Context) error, error) {
	if !m.spec.GetFills() {
		return nil, nil
	}
	var begun protocolv1.LoginsFillBegun
	if err := m.call(ctx, &protocolv1.LoginsFillBegin{Session: session}, &begun); err != nil {
		return nil, err
	}
	if begun.GetLocked() {
		return nil, vault.ErrLocked
	}
	window := begun.GetWindow()
	return func(ctx context.Context) error {
		return m.call(ctx, &protocolv1.LoginsFillEnd{Window: window}, &protocolv1.LoginsFillEnded{})
	}, nil
}

// sections registers config sections for running extension password managers.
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
		domain := &config.Domain{
			Domain:   "vault",
			Service:  vaultv1connect.VaultServiceName,
			RPCs:     []string{"List", "SetSource", "Unlock", "Lock"},
			Resource: o.name,
			Label:    "Vault",
		}
		out = append(out, config.Section{Key: vaultconfig.Key + "." + o.name, Parent: vaultconfig.Key, Title: title,
			About: cmp.Or(o.spec.GetAbout(), "Website accounts from "+o.extension.Title()+" extension"), Order: order,
			Domain: domain,
			Settings: []config.Setting{{Key: vaultconfig.Of(o.name, vaultconfig.Enabled), Title: "Accounts",
				About: fmt.Sprintf("Offer website accounts from %s while its extension is running.", title), Default: true, Custom: true,
				Domain: domain.Clone()}}})
	}
	return out
}
