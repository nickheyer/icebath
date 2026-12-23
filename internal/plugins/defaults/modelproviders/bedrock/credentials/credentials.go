package credentials

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

const (
	// detectFor is the cooldown after credential chain discovery finds no instance role.
	detectFor = time.Minute
	// walkWait is the timeout for probing the credential chain before a request.
	walkWait = 10 * time.Second
)

// Source resolves Bedrock API keys or AWS SigV4 signers without making network calls during passive lookups.
type Source struct {
	mu sync.Mutex
	// chains caches aws.Chain instances keyed by icebath profile, AWS profile, credentials file, and endpoint flags.
	chains map[string]*aws.Chain
	// missed records the last time IMDS role detection failed for each chain key.
	missed map[string]time.Time
}

// Register registers the Bedrock credential source and returns it for other plugin packages.
func Register(registry *credentials.Registry) *Source {
	s := &Source{chains: map[string]*aws.Chain{}, missed: map[string]time.Time{}}
	registry.Register(s)
	return s
}

// profile returns the configured AWS profile name for account, or "" when unset.
func profile(account credentials.Account) string {
	if account.Name == "" {
		return ""
	}
	return strings.TrimSpace(account.Fields.GetString(bedrockconfig.Profile))
}

// switches parses the provider's FIPS and DualStack boolean overrides, returning nil if unset or invalid.
func switches(account credentials.Account) (fips, dual *bool) {
	read := func(key string) *bool {
		value := strings.TrimSpace(account.Provider.Settings.GetString(key))
		on, err := aws.Flag(key, value)
		if value == "" || err != nil {
			return nil
		}
		return &on
	}
	return read(bedrockconfig.FIPS), read(bedrockconfig.DualStack)
}

// unread returns an error if either FIPS or DualStack contains an invalid boolean string.
func unread(account credentials.Account) error {
	for _, key := range []string{bedrockconfig.FIPS, bedrockconfig.DualStack} {
		if value := strings.TrimSpace(account.Provider.Settings.GetString(key)); value != "" {
			if _, err := aws.Flag(account.Provider.Label()+"'s "+key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// credentialsPath returns the explicit AWS credentials file path configured on account.
func credentialsPath(account credentials.Account) string {
	if account.Name == "" {
		return ""
	}
	return strings.TrimSpace(account.Fields.GetString(bedrockconfig.CredentialsPath))
}

// scope returns the cache key identifying an account's credential chain and endpoint configuration.
func scope(account credentials.Account) string {
	settings := account.Provider.Settings
	return account.Fields.Profile() + "|" + profile(account) + "|" + credentialsPath(account) + "|" + strings.TrimSpace(settings.GetString(bedrockconfig.FIPS)) + "|" +
		strings.TrimSpace(settings.GetString(bedrockconfig.DualStack))
}

// chain returns a cached or newly built aws.Chain for account with MFA disabled.
func (s *Source) chain(account credentials.Account) *aws.Chain {
	key := scope(account)
	s.mu.Lock()
	defer s.mu.Unlock()
	chain, ok := s.chains[key]
	if !ok || chain.Stale() {
		fips, dual := switches(account)
		chain = aws.NewChain(aws.Options{Profile: profile(account), CredentialsFile: credentialsPath(account), Lookup: account.Fields.LookupEnv,
			Environ: account.Fields.Environ, MFA: aws.NoMFA, FIPS: fips, DualStack: dual, Switch: account.Provider.Label() + "'s settings"})
		s.chains[key] = chain
		delete(s.missed, key)
	}
	return chain
}

// Region returns the effective AWS region from settings, environment variables, AWS profile, or us-east-1.
func (s *Source) Region(account credentials.Account) string {
	if region := strings.TrimSpace(account.Provider.Settings.GetString(bedrockconfig.Region)); region != "" {
		return region
	}
	for _, name := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if v, _ := account.Fields.LookupEnv(name); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if region := s.chain(account).Region(); region != "" {
		return region
	}
	return bedrockconfig.DefaultRegion
}

// detect returns the planned AWS credential link name and whether IMDS probing is still needed.
func (s *Source) detect(account credentials.Account) (string, bool) {
	name, maybe := s.chain(account).Planned()
	if !maybe {
		return name, false
	}
	s.mu.Lock()
	missed, ok := s.missed[scope(account)]
	s.mu.Unlock()
	if ok && time.Since(missed) < detectFor {
		return "", false
	}
	return name, true
}

// Credential is unavailable while the account's runtime can't be called with the requested settings, such as FIPS in a region without an
// AWS FIPS host, or when no explicit Bedrock account is configured (no ambient auto-detection).
func (s *Source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != bedrockconfig.Name || account.Name == "" {
		return credentials.Credential{}, false
	}
	at, err := s.address(account)
	if err != nil {
		return credentials.Credential{}, false
	}
	if credential, ok := account.Lookup(providerconfig.APIKeyField, bedrockconfig.APIKeyEnv); ok {
		credential.Auth = provider.AuthAPIKey
		credential.BaseURL, credential.Region, credential.Endpoint = at.URL, s.Region(account), s.services(account)
		return credential, true
	}
	name, maybe := s.detect(account)
	if name == "" || maybe || account.Ignores(aws.Title(name)) {
		return credentials.Credential{}, false
	}
	origin := credentials.External
	if credentialsPath(account) != "" {
		origin = credentials.Saved
	} else if name == "env" {
		origin = credentials.Environment
	}
	chain, region := s.chain(account), s.Region(account)
	return credentials.Credential{Auth: provider.AuthAWSSigV4, Origin: origin, Source: aws.Title(name), Sign: signer(chain, region),
		BaseURL: at.URL, Region: region, Endpoint: s.services(account)}, true
}

// Due reports whether an IMDS probe is needed before sending a request.
func (s *Source) Due(account credentials.Account) bool {
	if account.Spec() != bedrockconfig.Name || account.Name == "" {
		return false
	}
	if _, ok := account.Lookup(providerconfig.APIKeyField, bedrockconfig.APIKeyEnv); ok {
		return false
	}
	_, maybe := s.detect(account)
	return maybe
}

// Renew probes the credential chain for an instance role when Due is true.
func (s *Source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !s.Due(account) {
		return false, nil
	}
	walk, cancel := context.WithTimeout(ctx, walkWait)
	defer cancel()
	if _, err := s.chain(account).Retrieve(walk); err != nil {
		s.mu.Lock()
		s.missed[scope(account)] = time.Now()
		s.mu.Unlock()
		return true, err
	}
	return true, nil
}

// address resolves the Bedrock runtime endpoint URL from BaseURL, AWS config, or region/variant defaults.
func (s *Source) address(account credentials.Account) (aws.Endpoint, error) {
	if err := unread(account); err != nil {
		return aws.Endpoint{}, err
	}
	region := s.Region(account)
	if base := strings.TrimSpace(account.Provider.Spec.BaseURL); account.Provider.Address.Set && base != "" {
		return aws.Resolve(bedrockconfig.Runtime, region, aws.Choice{}, base, account.Provider.Label()+"'s Base URL")
	}
	return s.chain(account).Endpoint(bedrockconfig.Runtime, region)
}

// others returns the Bedrock service Route.Endpoint supports under the service ID, or false if it supports none.
func others(service string) (aws.Service, bool) {
	switch service {
	case bedrockconfig.Control.ID:
		return bedrockconfig.Control, true
	case bedrockconfig.Runtime.ID:
		return bedrockconfig.Runtime, true
	}
	return aws.Service{}, false
}

// services returns a resolver function for Bedrock control and runtime endpoints in a given region.
func (s *Source) services(account credentials.Account) func(service, region string) (string, error) {
	chain := s.chain(account)
	return func(service, region string) (string, error) {
		target, ok := others(service)
		if !ok {
			return "", fmt.Errorf("Unknown Bedrock service %s.", service)
		}
		at, err := chain.Endpoint(target, region)
		return at.URL, err
	}
}

// Choice returns the effective FIPS and dual-stack endpoint flags and their configuration sources.
func (s *Source) Choice(account credentials.Account) (aws.Choice, error) {
	if err := unread(account); err != nil {
		return aws.Choice{}, err
	}
	return s.chain(account).Choice()
}

// Call titles reported in Bedrock status and doctor checks.
const (
	Runtime      = "runtime"
	ControlPlane = "control plane"
	SignIn       = "sign-in"
	Renewal      = "sign-in renewal"
	Identity     = "identity check"
)

// Calls returns the Bedrock runtime, control plane, sign-in, and STS endpoints used by account.
func (s *Source) Calls(account credentials.Account) []Call {
	region := s.Region(account)
	runtime, err := s.address(account)
	calls := []Call{{Title: Runtime, Endpoint: runtime, Err: err}}
	chain := s.chain(account)
	control, err := chain.Endpoint(bedrockconfig.Control, region)
	calls = append(calls, Call{Title: ControlPlane, Endpoint: control, Err: err})
	if account.Name == "" {
		return calls
	}
	if _, ok := account.Lookup(providerconfig.APIKeyField, bedrockconfig.APIKeyEnv); ok {
		return calls
	}
	name, _ := s.detect(account)
	switch name {
	case "assume-role", "assume-role-with-web-identity":
		at, err := chain.STS()
		calls = append(calls, Call{Title: SignIn, Endpoint: at, Err: err})
	case "sso":
		portal, oidc, err := chain.SSO()
		calls = append(calls, Call{Title: SignIn, Endpoint: portal, Err: err}, Call{Title: Renewal, Endpoint: oidc, Err: err})
	}
	at, err := chain.Endpoint(aws.STS(), region)
	return append(calls, Call{Title: Identity, Endpoint: at, Err: err})
}

// Call describes a single AWS endpoint used by a Bedrock provider.
type Call struct {
	Title    string
	Endpoint aws.Endpoint
	Err      error
}

// Report returns Bedrock credential and endpoint details, checking STS identity and model access when requested.
func (s *Source) Report(ctx context.Context, account credentials.Account) ([]credentials.Detail, bool) {
	if account.Spec() != bedrockconfig.Name {
		return nil, false
	}
	hosts := s.hosts(account)
	if account.Name == "" {
		return hosts, true
	}
	if _, ok := account.Lookup(providerconfig.APIKeyField, bedrockconfig.APIKeyEnv); ok {
		return hosts, true
	}
	name, maybe := s.detect(account)
	if name == "" {
		return hosts, true
	}
	// Display user-written region and profile names when they match the resolved values.
	settings := account.Provider.Settings
	region := s.Region(account)
	if strings.TrimSpace(settings.GetString(bedrockconfig.Region)) == region {
		region = cmp.Or(strings.TrimSpace(settings.WrittenString(bedrockconfig.Region)), region)
	}
	details := []credentials.Detail{{Name: "Signs in with", Value: aws.Title(name)}, {Name: "Region", Value: region}}
	if p := profile(account); p != "" {
		p = cmp.Or(strings.TrimSpace(account.Fields.WrittenString(bedrockconfig.Profile)), p)
		details = append(details, credentials.Detail{Name: "AWS profile", Value: p})
	}
	if keyFile := credentialsPath(account); keyFile != "" {
		details = append(details, credentials.Detail{Name: "Credentials file", Value: keyFile})
	}
	details = append(details, hosts...)
	if maybe {
		return append(details, credentials.Detail{Name: "State", Value: "The first request will check whether the computer icebath runs on has an AWS instance role."}), true
	}
	if !credentials.Checks(ctx) {
		return details, true
	}
	ctx = aws.Viewing(ctx)
	identity := "Unknown (AWS STS did not respond)"
	chain := s.chain(account)
	if keys, err := chain.Retrieve(ctx); err == nil {
		if at, err := chain.Endpoint(aws.STS(), region); err != nil {
			identity = err.Error()
		} else if arn, err := aws.Identity(ctx, account.Fields.Getenv, keys, at); err == nil {
			identity = arn
		}
	} else if needed, ok := errors.AsType[*aws.LoginNeeded](err); ok {
		identity = needed.Error()
	} else {
		identity = err.Error()
	}
	details = append(details, credentials.Detail{Name: "Identity", Value: identity})
	if count, err := verify(ctx, account.Fields.Getenv, chain, region); err != nil {
		details = append(details, credentials.Detail{Name: "Bedrock", Value: err.Error()})
	} else {
		details = append(details, credentials.Detail{Name: "Bedrock", Value: fmt.Sprintf("Reachable (%d models)", count)})
	}
	return details, true
}

// hosts formats the runtime address and FIPS/dual-stack endpoint flags for Report.
func (s *Source) hosts(account credentials.Account) []credentials.Detail {
	at, err := s.address(account)
	if err != nil {
		return []credentials.Detail{{Name: "Address", Value: err.Error()}}
	}
	details := []credentials.Detail{{Name: "Address", Value: at.URL}}
	if at.Configured != "" {
		details = append(details, credentials.Detail{Name: "Address from", Value: at.Configured})
	}
	choice, err := s.chain(account).Choice()
	if err != nil {
		return append(details, credentials.Detail{Name: "Hosts", Value: err.Error()})
	}
	asked := func(on bool, from string) string {
		switch {
		case on && from != "":
			return "On (" + from + ")"
		case on:
			return "On"
		case from != "":
			return "Off (" + from + ")"
		}
		return "Off"
	}
	return append(details, credentials.Detail{Name: "FIPS hosts", Value: asked(choice.FIPS, choice.FIPSFrom)},
		credentials.Detail{Name: "Dual-stack hosts", Value: asked(choice.DualStack, choice.DualStackFrom)})
}

// Why returns a human-readable explanation when account has no active credential.
func (s *Source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != bedrockconfig.Name {
		return "", false
	}
	if _, err := s.address(account); err != nil {
		return err.Error(), true
	}
	label := account.Provider.Label()
	if account.Name == "" {
		return fmt.Sprintf("%s requires an explicit account. Scan AWS credentials, pick a credentials file, or add a Bedrock API key in /providers.", label), true
	}
	if _, ok := account.Lookup(providerconfig.APIKeyField, bedrockconfig.APIKeyEnv); ok {
		return "", false
	}
	switch name, maybe := s.detect(account); {
	case maybe:
		return fmt.Sprintf("%s found no AWS credentials on the computer icebath runs on, so the first request will check for an "+
			"instance role. Sign in with aws sso login or aws configure on that computer, or connect an AWS profile, a credentials file "+
			"or a Bedrock API key in /providers.", label), true
	case name == "":
		return fmt.Sprintf("%s requires AWS credentials. Sign in with aws sso login or aws configure on the computer icebath runs on, "+
			"or connect an AWS profile, a credentials file or a Bedrock API key in /providers.", label), true
	case account.Ignores(aws.Title(name)):
		return fmt.Sprintf("%s ignores AWS credentials from %s. Re-enable them in /providers or add a Bedrock API key.", label,
			aws.Title(name)), true
	}
	return "", false
}

// SignIns returns the sign-in flows for Amazon Bedrock accounts.
func (*Source) SignIns() []credentials.SignIn {
	return []credentials.SignIn{ScanAWS, CredentialsFile}
}
