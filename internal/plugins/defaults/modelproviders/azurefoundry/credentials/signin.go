package credentials

import (
	"context"
	"errors"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Entra connects an Azure Foundry account via Microsoft Entra ID (service principal or local Azure credentials).
var Entra = credentials.SignIn{Spec: azurefoundryconfig.Name, Title: "Microsoft Entra ID", Type: credentials.OAuth, Run: signInEntra}

func settingString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var decoded string
	if yaml.Unmarshal([]byte(raw), &decoded) == nil {
		return strings.TrimSpace(decoded)
	}
	return raw
}

func signInEntra(p *credentials.Prompter) (credentials.Signed, error) {
	ask := func(label string, secret bool) (string, error) {
		typed, ok := p.Ask(label, secret)
		if !ok {
			return "", credentials.ErrCancelled
		}
		return strings.TrimSpace(typed), nil
	}
	fields := map[string]any{azurefoundryconfig.AuthMode: azurefoundryconfig.EntraID}
	tenant, err := ask("Tenant ID of a service principal (or leave empty to use local Azure credentials, such as az login): ", false)
	if err != nil {
		return credentials.Signed{}, err
	}
	if tenant != "" {
		if err := validTenant(tenant); err != nil {
			return credentials.Signed{}, err
		}
		client, err := ask("Client ID: ", false)
		if err != nil {
			return credentials.Signed{}, err
		}
		if client == "" {
			return credentials.Signed{}, errors.New("A service principal requires a client ID.")
		}
		fields[azurefoundryconfig.TenantID], fields[azurefoundryconfig.ClientID] = tenant, client
		secret, err := ask("Client secret (or leave empty to use a certificate): ", true)
		if err != nil {
			return credentials.Signed{}, err
		}
		if secret != "" {
			fields[azurefoundryconfig.ClientSecret] = secret
		} else {
			path, err := ask("Certificate file, PEM or PFX: ", false)
			if err != nil {
				return credentials.Signed{}, err
			}
			if path == "" {
				return credentials.Signed{}, errors.New("A service principal requires a client secret or certificate.")
			}
			// Resolve relative paths and ~ against the user's home directory.
			located, err := azurefoundryconfig.CertificateFile.Located(path)
			if err != nil {
				return credentials.Signed{}, err
			}
			fields[azurefoundryconfig.CertificatePath] = located
			password, err := ask("Certificate password (or leave empty if unencrypted): ", true)
			if err != nil {
				return credentials.Signed{}, err
			}
			if password != "" {
				fields[azurefoundryconfig.CertificatePassword] = password
			}
		}
	}
	e := environment(func(name string) (string, bool) {
		if field, ok := overlay()[name]; ok {
			if value, _ := fields[field].(string); value != "" {
				return value, true
			}
		}
		value := p.Env(name)
		return value, value != ""
	})
	m := &minter{scope: scopeOf(settingString(p.Settings[azurefoundryconfig.EntraScope])), own: tenant != ""}
	if m.own {
		m.credential, m.failed = own(e)
	} else {
		var built *chain
		tools := machine{vars: func() map[string]string { return tooling(e) }}
		if built, m.failed = defaultChain(e, tools, false, p.Open, func(string) bool { return false }); m.failed == nil {
			m.credential = built
		}
	}
	if m.failed != nil {
		return credentials.Signed{}, m.failed
	}
	ctx := p.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	p.Say("")
	p.Say("Verifying Microsoft Entra ID token acquisition (timeout: %s).", strs.Span(probeWait))
	t, late, err := probe(ctx, m, probeWait)
	if late || err != nil {
		if credentials.Cancelled(err) {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		text, hint := "Microsoft Entra ID did not return a token within "+strs.Span(probeWait)+".", probeHint
		if !late {
			text, hint = err.Error(), entraHint
		}
		p.Say("⚠ %s", text)
		p.Say("  %s", hint)
		answer, err := ask("Save these Entra ID settings anyway and check them later? [Y/n]: ", false)
		if err != nil {
			return credentials.Signed{}, err
		}
		switch strings.ToLower(answer) {
		case "", "y", "yes":
			return credentials.Signed{Fields: fields}, nil
		}
		p.Say("Nothing was saved.")
		return credentials.Signed{}, credentials.ErrCancelled
	}
	via := "local Azure credentials"
	if found := sources(e); len(found) > 0 {
		via = strings.Join(found, ", ")
	}
	if m.own {
		via = SignedInBy(m.answered())
	}
	p.Say("✓ Acquired Microsoft Entra ID token via %s for %s.", via, m.scope)
	return credentials.Signed{Fields: fields, Identity: identity(t.value)}, nil
}
