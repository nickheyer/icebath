package credentials

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

const (
	// How long a walk of the chain that found no instance role is believed
	detectFor = time.Minute
	// Longest a walk of the chain before a request may take
	walkWait = 10 * time.Second
)

// A Bedrock API key of the account or of AWS_BEARER_TOKEN_BEDROCK, otherwise the AWS credential chain, which signs each request by SigV4.
// Which sign-in of the chain is in use is read from the variables and the shared AWS files alone, so a look at the provider never asks AWS
// or runs a program. Only the instance's role needs its metadata service asked, which the renewal before the first request does
type Source struct {
	mu sync.Mutex
	// Chain of each AWS profile of each icebath profile, kept so its keys renew in place, each reading the environment of its own icebath
	// profile, so two profiles never sign with each other's keys, and built again once the shared AWS files change
	chains map[string]*aws.Chain
	// When the walk of each found no instance role
	missed map[string]time.Time
}

// Registers the source of Bedrock's credentials, which the plugin's other facets ask for the addresses of AWS its providers call
func Register(registry *credentials.Registry) *Source {
	s := &Source{chains: map[string]*aws.Chain{}, missed: map[string]time.Time{}}
	registry.Register(s)
	return s
}

// AWS profile the account signs with, the one its field names. AWS_PROFILE and then default for an account that names none and for the
// credential outside the accounts
func profile(account credentials.Account) string {
	if account.Name == "" {
		return ""
	}
	return strings.TrimSpace(account.Fields.GetString(bedrockconfig.Profile))
}

// The provider's own switches of FIPS and dual-stack hosts, nil for one left to AWS's variables and the AWS profile. true and false are
// read as AWS reads them and anything else, written by hand in the settings file, as neither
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

// A switch of the provider that is neither empty, true nor false, said in words. nil when both read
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

// Explicit AWS credentials file configured on the account, empty when none.
func credentialsPath(account credentials.Account) string {
	if account.Name == "" {
		return ""
	}
	return strings.TrimSpace(account.Fields.GetString(bedrockconfig.CredentialsPath))
}

// Key of the chain and the look of the account: its icebath profile, whose environment the chain reads, its AWS profile, explicit credentials
// file, and its own switches of FIPS and dual-stack hosts
func scope(account credentials.Account) string {
	settings := account.Provider.Settings
	return account.Fields.Profile() + "|" + profile(account) + "|" + credentialsPath(account) + "|" + strings.TrimSpace(settings.GetString(bedrockconfig.FIPS)) + "|" +
		strings.TrimSpace(settings.GetString(bedrockconfig.DualStack))
}

// Chain of the provider's AWS profile, reading the variables of the account's profile and giving them to the programs it runs, with the
// provider's own switches of FIPS and dual-stack hosts over AWS's. It never asks for an MFA code, since no terminal is its own to ask on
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

// Region requests of the provider are signed for: its setting, otherwise AWS_REGION and AWS_DEFAULT_REGION, otherwise its AWS profile's,
// otherwise us-east-1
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
	return "us-east-1"
}

// Link of the chain a request would take, empty when none would. Maybe while only the instance metadata service could answer and no walk
// asked it yet, or the last one that found nothing was a while ago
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
	return credentials.Credential{Auth: provider.AuthAWSSigV4, Origin: origin, Source: aws.Title(name), Sign: aws.Signer(chain, "bedrock", region),
		BaseURL: at.URL, Region: region, Endpoint: s.services(account)}, true
}

// Whether a request needs the chain walked first: only the instance's role could sign, which its metadata service has not confirmed yet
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

// Walks the chain before a request while only the instance's role could sign, asking its metadata service. false for every other sign-in,
// whose keys the chain renews by itself as it signs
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

// address returns the provider's runtime address: the Base URL the user set, such as a VPC endpoint, which takes priority like an AWS
// client setting. Otherwise it is the runtime endpoint configured in the AWS settings, otherwise the AWS host in the provider's region with
// the requested FIPS and dual-stack variants. It returns an error when AWS does not publish such a host or a switch value is invalid
func (s *Source) address(account credentials.Account) (aws.Endpoint, error) {
	if err := unread(account); err != nil {
		return aws.Endpoint{}, err
	}
	region := s.Region(account)
	if base := strings.TrimSpace(account.Provider.Spec.BaseURL); account.Provider.Address.Set && base != "" {
		return aws.Resolve(aws.BedrockRuntime, region, aws.Choice{}, base, account.Provider.Label()+"'s Base URL")
	}
	return s.chain(account).Endpoint(aws.BedrockRuntime, region)
}

// Services of Bedrock Route.Endpoint answers for, by their names: the control plane as bedrock, the runtime as bedrock_runtime
var others = map[string]aws.Service{aws.BedrockControl.ID: aws.BedrockControl, aws.BedrockRuntime.ID: aws.BedrockRuntime}

// Address of another Bedrock service of the account in a region, resolved as its runtime's was: its configured endpoint, otherwise the host
// AWS publishes of what FIPS and dual-stack ask, an error in words where there is none
func (s *Source) services(account credentials.Account) func(service, region string) (string, error) {
	chain := s.chain(account)
	return func(service, region string) (string, error) {
		target, ok := others[service]
		if !ok {
			return "", fmt.Errorf("Bedrock has no service named %s.", service)
		}
		at, err := chain.Endpoint(target, region)
		return at.URL, err
	}
}

// What asks of AWS's hosts for the account, FIPS and dual-stack, and where each ask was read: its provider's switches, otherwise AWS's
// variables, otherwise the AWS profile. An error in words for a switch that does not read
func (s *Source) Choice(account credentials.Account) (aws.Choice, error) {
	if err := unread(account); err != nil {
		return aws.Choice{}, err
	}
	return s.chain(account).Choice()
}

// What calls each address of AWS a Bedrock provider calls, as the reports name it
const (
	Runtime      = "runtime"
	ControlPlane = "control plane"
	SignIn       = "sign-in"
	Renewal      = "sign-in renewal"
	Identity     = "identity check"
)

// Every address of AWS the account calls, by what calls it: the runtime, the control plane and the sign-in services behind its keys,
// each with the error in words of one that can't be used
func (s *Source) Calls(account credentials.Account) []Call {
	region := s.Region(account)
	runtime, err := s.address(account)
	calls := []Call{{Title: Runtime, Endpoint: runtime, Err: err}}
	chain := s.chain(account)
	control, err := chain.Endpoint(aws.BedrockControl, region)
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
	at, err := chain.Endpoint(aws.STS, region)
	return append(calls, Call{Title: Identity, Endpoint: at, Err: err})
}

// One address of AWS a Bedrock provider calls: what calls it, where it is, and why it can't be used, nil when it can
type Call struct {
	Title    string
	Endpoint aws.Endpoint
	Err      error
}

// What AWS signs the provider in as and where its calls go: the sign-in in use, the region and the profile, the runtime's address with
// whether it is a FIPS or dual-stack host and who asked so, and under a check the user asked for the identity STS names, read without
// renewing an SSO sign-in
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
	// The region and the profile the provider's settings name are shown as the user wrote them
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
		return append(details, credentials.Detail{Name: "State", Value: "The first request asks whether this machine has an AWS role."}), true
	}
	if !credentials.Checks(ctx) {
		return details, true
	}
	ctx = aws.Viewing(ctx)
	identity := "Not known, because AWS STS did not answer"
	chain := s.chain(account)
	if keys, err := chain.Retrieve(ctx); err == nil {
		if at, err := chain.Endpoint(aws.STS, region); err != nil {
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
	if count, err := aws.VerifyBedrock(ctx, account.Fields.Getenv, chain, region); err != nil {
		details = append(details, credentials.Detail{Name: "Bedrock", Value: err.Error()})
	} else {
		details = append(details, credentials.Detail{Name: "Bedrock", Value: fmt.Sprintf("Reachable (%d models)", count)})
	}
	return details, true
}

// Where the provider's runtime is called, and what is asked of AWS's hosts with who asked it, as the provider's page shows them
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
			return "On, asked by " + from
		case on:
			return "On"
		case from != "":
			return "Off, as " + from + " says"
		}
		return "Off"
	}
	return append(details, credentials.Detail{Name: "FIPS hosts", Value: asked(choice.FIPS, choice.FIPSFrom)},
		credentials.Detail{Name: "Dual-stack hosts", Value: asked(choice.DualStack, choice.DualStackFrom)})
}

// Why the account has no credential: its runtime can't be called as the user asked, no Bedrock API key and no AWS sign-in, one the
// provider ignores, or the instance's role the first request still asks for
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
		return fmt.Sprintf("%s finds no AWS sign-in on this computer, so the first request asks whether this machine has an AWS role. Sign in "+
			"with `aws sso login` or `aws configure`, or pick its AWS profile, credentials file, or Bedrock API key in /providers.", label), true
	case name == "":
		return fmt.Sprintf("%s needs an AWS sign-in. Sign in with `aws sso login` or `aws configure`, or pick its AWS profile, credentials file, or "+
			"Bedrock API key in /providers.", label), true
	case account.Ignores(aws.Title(name)):
		return fmt.Sprintf("%s ignores the AWS sign-in from %s. Turn it on again in /providers, or add a Bedrock API key there.", label,
			aws.Title(name)), true
	}
	return "", false
}
