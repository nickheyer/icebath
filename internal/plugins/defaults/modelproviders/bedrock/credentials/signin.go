package credentials

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// ScanAWS manually scans local AWS credentials/profiles and verifies Bedrock capability before saving the account.
var ScanAWS = credentials.SignIn{
	Spec:  bedrockconfig.Name,
	Title: "Scan AWS credentials",
	Type:  credentials.OAuth,
	Run:   scanAWS,
}

// CredentialsFileType is the auth add --type value for connecting via an explicit AWS credentials file.
// It is distinct from credentials.APIKey so plain Bedrock API keys (--type api-key / --key) are not treated as filenames.
const CredentialsFileType = "credentials-file"

// CredentialsFile connects an AWS Bedrock account using an explicit AWS credentials file path.
var CredentialsFile = credentials.SignIn{
	Spec:  bedrockconfig.Name,
	Title: "AWS credentials file",
	Type:  CredentialsFileType,
	Run:   credentialsFile,
}

func envLookup(env httpx.Env) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if env != nil {
			if v := env(name); v != "" {
				return v, true
			}
		}
		return os.LookupEnv(name)
	}
}

func settingString(settings map[string]string, key string) string {
	raw := strings.TrimSpace(settings[key])
	if raw == "" {
		return ""
	}
	var out string
	if yaml.Unmarshal([]byte(raw), &out) == nil {
		return strings.TrimSpace(out)
	}
	return raw
}

func pickRegion(p *credentials.Prompter, chain *aws.Chain, lookup func(string) (string, bool)) string {
	if region := settingString(p.Settings, bedrockconfig.Region); region != "" {
		return region
	}
	for _, name := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if v, _ := lookup(name); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if region := chain.Region(); region != "" {
		return region
	}
	return "us-east-1"
}

// listDenied reports whether err is an IAM authorization refusal on ListFoundationModels rather than invalid/expired credentials
// or a connectivity failure. AWS authenticates SigV4 credentials before evaluating IAM policy, so AccessDenied means the credentials
// themselves are valid for a least-privilege role that may still invoke Bedrock models.
func listDenied(err error) bool {
	var se *aws.ServiceError
	if !errors.As(err, &se) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(se.Code)) {
	case "accessdeniedexception", "accessdenied", "unauthorizedoperation":
		return true
	}
	return false
}

func verifyAndSign(p *credentials.Prompter, chain *aws.Chain, lookup func(string) (string, bool), chosenProfile, credsFile string) (credentials.Signed, error) {
	env := aws.Getenv(lookup)
	region := pickRegion(p, chain, lookup)
	p.Say("Checking AWS Bedrock access in %s...", region)
	keys, err := chain.Retrieve(p.Ctx)
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("AWS credentials could not be loaded: %w", err)
	}
	count, verifyErr := aws.VerifyBedrock(p.Ctx, env, chain, region)
	listRestricted := verifyErr != nil && listDenied(verifyErr)
	if verifyErr != nil && !listRestricted {
		return credentials.Signed{}, fmt.Errorf("AWS credentials do not have Bedrock access in %s: %w", region, verifyErr)
	}
	identity := chosenProfile
	if at, err := chain.Endpoint(aws.STS, region); err == nil {
		if arn, err := aws.Identity(p.Ctx, env, keys, at); err == nil && arn != "" {
			identity = arn
		}
	}
	if identity == "" {
		identity = cmp.Or(keys.Source, "aws")
	}
	fields := map[string]any{
		bedrockconfig.Source: cmp.Or(keys.Source, "aws"),
	}
	if chosenProfile != "" {
		fields[bedrockconfig.Profile] = chosenProfile
	}
	if credsFile != "" {
		fields[bedrockconfig.CredentialsPath] = credsFile
	}
	if listRestricted {
		p.Say("✓ Verified AWS credentials in %s (bedrock:ListFoundationModels is not granted on this role; model IDs can be set manually).", region)
	} else {
		p.Say("✓ Verified AWS Bedrock access in %s (%d text models available).", region, count)
	}
	return credentials.Signed{Identity: identity, Fields: fields}, nil
}

func scanAWS(p *credentials.Prompter) (credentials.Signed, error) {
	lookup := envLookup(p.Env)
	env := aws.Getenv(lookup)
	profiles := aws.SharedProfiles(env)
	chosen := strings.TrimSpace(p.Option("profile"))
	if chosen == "" {
		hasEnv := strings.TrimSpace(env("AWS_ACCESS_KEY_ID")) != ""
		switch {
		case len(profiles) > 1:
			p.Say("Found AWS profiles: %s", strings.Join(profiles, ", "))
			fallback := cmp.Or(strings.TrimSpace(env("AWS_PROFILE")), profiles[0])
			typed, ok := p.Ask(fmt.Sprintf("AWS profile to use (leave empty for %s): ", fallback), false)
			if !ok {
				return credentials.Signed{}, credentials.ErrCancelled
			}
			chosen = cmp.Or(strings.TrimSpace(typed), fallback)
		case len(profiles) == 1 && !hasEnv:
			chosen = profiles[0]
			p.Say("Found AWS profile %s.", chosen)
		case hasEnv:
			p.Say("Found AWS credentials in environment variables.")
		default:
			p.Say("No local AWS profiles found; checking default AWS credential chain.")
		}
	}
	chain := aws.NewChain(aws.Options{
		Profile: chosen,
		Lookup:  lookup,
		MFA:     aws.NoMFA,
	})
	return verifyAndSign(p, chain, lookup, chosen, "")
}

func credentialsFile(p *credentials.Prompter) (credentials.Signed, error) {
	keyPath := cmp.Or(strings.TrimSpace(p.Option("file")), strings.TrimSpace(p.Option("key")))
	if keyPath == "" {
		typed, ok := p.Ask("AWS credentials file path (e.g. ~/.aws/credentials): ", false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		keyPath = strings.TrimSpace(typed)
	}
	if keyPath == "" {
		return credentials.Signed{}, errors.New("No credentials file path was given.")
	}
	located, err := bedrockconfig.KeyFile.Located(keyPath)
	if err != nil {
		return credentials.Signed{}, err
	}
	keyPath = located.(string)
	lookup := envLookup(p.Env)
	profiles, err := aws.ProfilesInFile(keyPath, aws.Getenv(lookup))
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("The AWS credentials file %s could not be read: %w", keyPath, err)
	}
	if len(profiles) == 0 {
		return credentials.Signed{}, fmt.Errorf("No AWS profiles were found in %s.", keyPath)
	}
	chosen := strings.TrimSpace(p.Option("profile"))
	if chosen == "" {
		if len(profiles) == 1 {
			chosen = profiles[0]
		} else {
			fallback := profiles[0]
			if slices.Contains(profiles, "default") {
				fallback = "default"
			}
			p.Say("Profiles in %s: %s", keyPath, strings.Join(profiles, ", "))
			typed, ok := p.Ask(fmt.Sprintf("AWS profile (leave empty for %s): ", fallback), false)
			if !ok {
				return credentials.Signed{}, credentials.ErrCancelled
			}
			chosen = cmp.Or(strings.TrimSpace(typed), fallback)
		}
	}
	chain := aws.NewChain(aws.Options{
		Profile:         chosen,
		CredentialsFile: keyPath,
		Lookup:          lookup,
		MFA:             aws.NoMFA,
	})
	return verifyAndSign(p, chain, lookup, chosen, keyPath)
}
