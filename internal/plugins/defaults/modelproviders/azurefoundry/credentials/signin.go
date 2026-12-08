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

// Sign-in of an Azure Foundry account with Microsoft Entra ID: a service principal the account keeps, or the Azure sign-ins this machine
// already has (az login, azd, Azure PowerShell, a managed identity, the AZURE_ variables), checked by minting a token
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
	tenant, err := ask("Tenant ID of a service principal, or empty to use this computer's Azure sign-in, such as az login: ", false)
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
			return credentials.Signed{}, errors.New("A service principal needs its client ID.")
		}
		fields[azurefoundryconfig.TenantID], fields[azurefoundryconfig.ClientID] = tenant, client
		secret, err := ask("Client secret, or empty to use a certificate: ", true)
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
				return credentials.Signed{}, errors.New("A service principal needs its client secret or its certificate.")
			}
			// The one rule of a path: the whole path, ~ the home folder, the file there
			located, err := azurefoundryconfig.CertificateFile.Located(path)
			if err != nil {
				return credentials.Signed{}, err
			}
			fields[azurefoundryconfig.CertificatePath] = located
			password, err := ask("Certificate password, or empty for none: ", true)
			if err != nil {
				return credentials.Signed{}, err
			}
			if password != "" {
				fields[azurefoundryconfig.CertificatePassword] = password
			}
		}
	}
	e := environment(func(name string) (string, bool) {
		if field, ok := overlay[name]; ok {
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
	p.Say("Checking that Microsoft Entra ID gives a token, for up to %s.", strs.Span(probeWait))
	t, late, err := probe(ctx, m, probeWait)
	if late || err != nil {
		if credentials.Cancelled(err) {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		text, hint := "Microsoft Entra ID gave no token within "+strs.Span(probeWait)+".", probeHint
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
	via := "the usual Azure sign-ins"
	if found := sources(e); len(found) > 0 {
		via = strings.Join(found, ", ")
	}
	if m.own {
		via = SignedInBy(m.answered())
	}
	p.Say("✓ Microsoft Entra ID gave a token through %s, for %s.", via, m.scope)
	return credentials.Signed{Fields: fields, Identity: identity(t.value)}, nil
}
