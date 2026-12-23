package credentials

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// ScanAWSType is the sign-in type for the AWS credentials and profiles of the computer icebath runs on.
const ScanAWSType = "aws-profile"

// ScanAWS scans the AWS credentials and profiles of the computer icebath runs on and verifies Bedrock capability before saving the
// account.
var ScanAWS = credentials.SignIn{
	Spec:     bedrockconfig.Name,
	Title:    "Scan AWS credentials",
	About:    "Use an AWS profile or credentials found on the icebath computer",
	Type:     ScanAWSType,
	Run:      scanAWS,
	Local:    true,
	Attended: true,
}

// CredentialsFileType is the sign-in type for an explicit AWS credentials file, apart from API keys.
const CredentialsFileType = "credentials-file"

// CredentialsFile connects an AWS Bedrock account with an explicit AWS credentials file: its contents, kept in the profile, or a path on
// the computer icebath runs on.
var CredentialsFile = credentials.SignIn{
	Spec:     bedrockconfig.Name,
	Title:    "AWS credentials file",
	About:    "Paste an AWS credentials file or give its path",
	Type:     CredentialsFileType,
	Run:      credentialsFile,
	File:     true,
	Attended: true,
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
	return bedrockconfig.DefaultRegion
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
	count, verifyErr := verify(p.Ctx, env, chain, region)
	listRestricted := verifyErr != nil && listDenied(verifyErr)
	if verifyErr != nil && !listRestricted {
		return credentials.Signed{}, fmt.Errorf("AWS credentials do not have Bedrock access in %s: %w", region, verifyErr)
	}
	identity := chosenProfile
	if at, err := chain.Endpoint(aws.STS(), region); err == nil {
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
		p.Say("Verified AWS credentials in %s. This role is not granted bedrock:ListFoundationModels, so set model IDs by hand.", region)
	} else {
		p.Say("Verified AWS Bedrock access in %s, with %d text models available.", region, count)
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
			p.Say("No AWS profiles were found on the computer icebath runs on, so the default AWS credential chain is checked.")
		}
	}
	chain := aws.NewChain(aws.Options{
		Profile: chosen,
		Lookup:  lookup,
		MFA:     aws.NoMFA,
	})
	return verifyAndSign(p, chain, lookup, chosen, "")
}

// credentialsFile signs in with an AWS credentials file: a "file" or "key" option or the answer to the question names its path, or holds
// the file itself, which is kept as a file of the profile that the account names as it names a path.
func credentialsFile(p *credentials.Prompter) (credentials.Signed, error) {
	keyPath := cmp.Or(strings.TrimSpace(p.Option("file")), strings.TrimSpace(p.Option("key")))
	if keyPath == "" {
		typed, ok := p.AskFile("AWS credentials file: its contents, or a path on the computer icebath runs on, such as ~/.aws/credentials")
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		keyPath = strings.TrimSpace(typed)
	}
	if keyPath == "" {
		return credentials.Signed{}, errors.New("No credentials file or path was given.")
	}
	if !awsINI(keyPath) {
		return fromFile(p, keyPath)
	}
	kept, err := p.KeepFile(bedrockconfig.Name, "ini", []byte(keyPath+"\n"))
	if err != nil {
		return credentials.Signed{}, err
	}
	signed, err := fromFile(p, kept)
	if err != nil {
		// A sign-in that saved no account leaves no file behind.
		os.Remove(kept)
	}
	return signed, err
}

// fromFile signs in with the AWS credentials file at keyPath.
func fromFile(p *credentials.Prompter, keyPath string) (credentials.Signed, error) {
	located, err := bedrockconfig.KeyFile.Located(keyPath)
	if err != nil {
		return credentials.Signed{}, err
	}
	keyPath = located.(string)
	lookup := envLookup(p.Env)
	profiles, err := aws.ProfilesInFile(keyPath, aws.Getenv(lookup))
	if err != nil {
		return credentials.Signed{}, fmt.Errorf("Failed to read AWS credentials file %s: %w", keyPath, err)
	}
	if len(profiles) == 0 {
		return credentials.Signed{}, fmt.Errorf("No AWS profiles found in %s.", keyPath)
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

// awsINI reports whether text is the contents of an AWS credentials or config file rather than a path: its first line that is neither
// blank nor a comment is a [profile] header.
func awsINI(text string) bool {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		return len(line) > 2 && strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]")
	}
	return false
}
