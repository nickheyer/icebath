package credentials

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"net/url"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Entra connects an Azure Foundry account via Microsoft Entra ID: a service principal with a secret or a certificate, or the Azure
// credentials of the computer icebath runs on, whose interactive browser member may end with the browser coming back to a loopback
// listener.
var Entra = credentials.SignIn{Spec: azurefoundryconfig.Name, Title: "Microsoft Entra ID", Type: credentials.OAuth, Run: signInEntra, Local: true,
	Loopback: true, File: true, Attended: true}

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

func signInEntra(p *credentials.Prompter) (_ credentials.Signed, failure error) {
	ask := func(label string, secret bool) (string, error) {
		typed, ok := p.Ask(label, secret)
		if !ok {
			return "", credentials.ErrCancelled
		}
		return strings.TrimSpace(typed), nil
	}
	fields := map[string]any{azurefoundryconfig.AuthMode: azurefoundryconfig.EntraID}
	tenant, err := ask("Tenant ID of a service principal, or nothing to use the Azure credentials of the computer icebath runs on, "+
		"such as az login", false)
	if err != nil {
		return credentials.Signed{}, err
	}
	if tenant != "" {
		if err := validTenant(tenant); err != nil {
			return credentials.Signed{}, err
		}
		client, err := ask("Client ID", false)
		if err != nil {
			return credentials.Signed{}, err
		}
		if client == "" {
			return credentials.Signed{}, errors.New("A service principal requires a client ID.")
		}
		fields[azurefoundryconfig.TenantID], fields[azurefoundryconfig.ClientID] = tenant, client
		secret, err := ask("Client secret, or nothing to use a certificate", true)
		if err != nil {
			return credentials.Signed{}, err
		}
		if secret != "" {
			fields[azurefoundryconfig.ClientSecret] = secret
		} else {
			answer, ok := p.AskFile("Certificate, PEM or PFX: the file's contents, a PFX file in base64, or a path on the computer " +
				"icebath runs on")
			if !ok {
				return credentials.Signed{}, credentials.ErrCancelled
			}
			path, err := certificateFile(p, strings.TrimSpace(answer))
			if err != nil {
				return credentials.Signed{}, err
			}
			if credentials.Kept(p.Folder, path) {
				defer func() {
					if failure != nil {
						// A sign-in that saved no account leaves no file behind.
						os.Remove(path)
					}
				}()
			}
			fields[azurefoundryconfig.CertificatePath] = path
			password, err := ask("Certificate password, or nothing for a certificate without one", true)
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
	// The interactive browser member waits for the browser as long as the client asked each wait of the sign-in to last.
	callback := p.Wait(callbackWait)
	if m.own {
		m.credential, m.failed = own(e)
	} else {
		var built *chain
		tools := machine{vars: func() map[string]string { return tooling(e) }}
		// The interactive browser member shows its link as every browser sign-in does, so a client anywhere is given the link and the
		// loopback address it leads back to, and opens it in the user's browser. A person whose browser cannot reach that address is told
		// how its return gets here (Prompter.Tunnel) and pastes the address the browser ended on, which goes to the listener the member
		// opened through p.Listen.
		show := func(link string) error {
			if p.Show != nil {
				p.Show(link, "")
			}
			if address, err := url.Parse(link); err == nil {
				p.Tunnel(address.Query().Get("redirect_uri"))
			}
			p.OpenBrowser(link)
			return nil
		}
		if built, m.failed = defaultChain(e, tools, false, show, p.Listen, callback, func(string) bool { return false }); m.failed == nil {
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
	// A browser sign-in waits for the person to finish it in the browser, or to paste the address it ended on, which takes longer than
	// a token from a local credential. The wait outlasts the member's own wait for the browser by the token request that follows, so the
	// question below is asked only once the member stopped listening: an address pasted while it listens reaches its listener, and is
	// never taken as the answer to that question.
	wait := probeWait
	if c, ok := m.credential.(*chain); ok && c.interactive() {
		wait = outlasting(callback)
	}
	p.Say("Checking that Microsoft Entra ID gives a token, for up to %s.", strs.Span(wait))
	t, late, err := probe(ctx, m, wait)
	if late || err != nil {
		if credentials.Cancelled(err) {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		text, hint := "Microsoft Entra ID did not return a token within "+strs.Span(wait)+".", probeHint
		if !late {
			text, hint = err.Error(), entraHint
		}
		p.Say("%s", text)
		p.Say("%s", hint)
		answer, err := ask("Save these Entra ID settings anyway and check them later? Answer yes or no, or nothing for yes", false)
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
	via := "the Azure credentials of the icebath computer"
	if found := sources(e); len(found) > 0 {
		via = strings.Join(found, ", ")
	}
	if m.own {
		via = SignedInBy(m.answered())
	}
	p.Say("Microsoft Entra ID gave a token through %s for %s.", via, m.scope)
	return credentials.Signed{Fields: fields, Identity: identity(t.value)}, nil
}

// certificateFile returns the path of the certificate answer names: answer itself when it is a path on the computer icebath runs on, or
// a file of the profile kept with what answer holds, the contents of a PEM file or a PFX file in base64.
func certificateFile(p *credentials.Prompter, answer string) (string, error) {
	switch {
	case answer == "":
		return "", errors.New("A service principal requires a client secret or certificate.")
	case strings.Contains(answer, "-----BEGIN"):
		return p.KeepFile(azurefoundryconfig.Name, "pem", []byte(answer+"\n"))
	}
	if !fsx.Exists(fsx.ExpandHome(answer)) {
		if der, ok := pasted(answer); ok {
			return p.KeepFile(azurefoundryconfig.Name, "pfx", der)
		}
	}
	// Resolve relative paths and ~ against the user's home directory.
	located, err := azurefoundryconfig.CertificateFile.Located(answer)
	if err != nil {
		return "", err
	}
	path, _ := located.(string)
	return path, nil
}

// pasted decodes text as a PFX file in base64 and reports whether it is one: what it decodes to is a DER sequence long enough to hold a
// certificate.
func pasted(text string) ([]byte, bool) {
	der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
	return der, err == nil && len(der) >= 100 && der[0] == 0x30
}

// outlasting returns how long to wait for a token from a browser sign-in whose browser has callback to come back: that, and the token
// request after it, holding at the longest wait a duration holds rather than wrapping around.
func outlasting(callback time.Duration) time.Duration {
	if callback > math.MaxInt64-exchangeWait {
		return math.MaxInt64
	}
	return callback + exchangeWait
}
