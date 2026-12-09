package aws

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every address of AWS a Bedrock provider calls, for regions with FIPS and dual-stack on and off, each host as AWS publishes it: the
// Bedrock runtime and control plane tables of docs.aws.amazon.com/general/latest/gr/bedrock.html, the STS table of .../gr/sts.html, the
// IAM Identity Center OIDC table of .../gr/sso.html, the portal's hosts of aws-sdk-go-v2 service/sso/internal/endpoints, Mantle's of
// docs.aws.amazon.com/bedrock/latest/userguide/endpoints.html, and China's suffix of aws-sdk-go-v2's partitions.json. An empty host is a
// variant AWS publishes none of there, which must be refused, never sent to another host
func TestEndpoints(t *testing.T) {
	none, fips, dual, both := Variant{}, Variant{FIPS: true}, Variant{DualStack: true}, Variant{FIPS: true, DualStack: true}
	cases := []struct {
		service Service
		region  string
		asked   Variant
		host    string
	}{
		// "| US East (N. Virginia) | us-east-1 | bedrock-runtime.us-east-1.amazonaws.com<br>bedrock-runtime-fips.us-east-1.amazonaws.com |"
		{BedrockRuntime, "us-east-1", none, "bedrock-runtime.us-east-1.amazonaws.com"},
		{BedrockRuntime, "us-east-1", fips, "bedrock-runtime-fips.us-east-1.amazonaws.com"},
		{BedrockRuntime, "us-east-1", dual, ""},
		{BedrockRuntime, "us-east-1", both, ""},
		// "| US East (Ohio) | us-east-2 | bedrock-runtime.us-east-2.amazonaws.com<br>bedrock-runtime-fips.us-east-2.amazonaws.com |"
		{BedrockRuntime, "us-east-2", fips, "bedrock-runtime-fips.us-east-2.amazonaws.com"},
		// "| US West (Oregon) | us-west-2 | bedrock-runtime.us-west-2.amazonaws.com<br>bedrock-runtime-fips.us-west-2.amazonaws.com |"
		{BedrockRuntime, "us-west-2", fips, "bedrock-runtime-fips.us-west-2.amazonaws.com"},
		// "| Canada (Central) | ca-central-1 | bedrock-runtime.ca-central-1.amazonaws.com<br>bedrock-runtime-fips.ca-central-1.amazonaws.com |"
		{BedrockRuntime, "ca-central-1", fips, "bedrock-runtime-fips.ca-central-1.amazonaws.com"},
		// "| AWS GovCloud (US-West) | us-gov-west-1 | bedrock-runtime.us-gov-west-1.amazonaws.com<br>bedrock-runtime-fips.us-gov-west-1.amazonaws.com |"
		{BedrockRuntime, "us-gov-west-1", none, "bedrock-runtime.us-gov-west-1.amazonaws.com"},
		{BedrockRuntime, "us-gov-west-1", fips, "bedrock-runtime-fips.us-gov-west-1.amazonaws.com"},
		{BedrockRuntime, "us-gov-west-1", dual, ""},
		// "| AWS GovCloud (US-East) | us-gov-east-1 | bedrock-runtime.us-gov-east-1.amazonaws.com<br>bedrock-runtime-fips.us-gov-east-1.amazonaws.com |"
		{BedrockRuntime, "us-gov-east-1", fips, "bedrock-runtime-fips.us-gov-east-1.amazonaws.com"},
		// "| Europe (Ireland) | eu-west-1 | bedrock-runtime.eu-west-1.amazonaws.com |"
		{BedrockRuntime, "eu-west-1", none, "bedrock-runtime.eu-west-1.amazonaws.com"},
		{BedrockRuntime, "eu-west-1", fips, ""},
		{BedrockRuntime, "eu-west-1", dual, ""},
		{BedrockRuntime, "eu-west-1", both, ""},
		// The runtime table has no us-west-1 FIPS host though the control plane's has one
		{BedrockRuntime, "us-west-1", fips, ""},
		// aws-cn: "Variant 0: \"bedrock-runtime.{region}.amazonaws.com.cn\""
		{BedrockRuntime, "cn-north-1", none, "bedrock-runtime.cn-north-1.amazonaws.com.cn"},
		{BedrockRuntime, "cn-north-1", fips, ""},
		// "| US East (N. Virginia) | us-east-1 | bedrock.us-east-1.amazonaws.com<br>bedrock-fips.us-east-1.amazonaws.com |"
		{BedrockControl, "us-east-1", none, "bedrock.us-east-1.amazonaws.com"},
		{BedrockControl, "us-east-1", fips, "bedrock-fips.us-east-1.amazonaws.com"},
		{BedrockControl, "us-east-1", dual, ""},
		{BedrockControl, "us-east-1", both, ""},
		// "| US West (N. California) | us-west-1 | bedrock.us-west-1.amazonaws.com<br>bedrock-fips.us-west-1.amazonaws.com |"
		{BedrockControl, "us-west-1", fips, "bedrock-fips.us-west-1.amazonaws.com"},
		// "| Canada West (Calgary) | ca-west-1 | bedrock.ca-west-1.amazonaws.com<br>bedrock-fips.ca-west-1.amazonaws.com |"
		{BedrockControl, "ca-west-1", fips, "bedrock-fips.ca-west-1.amazonaws.com"},
		// "| AWS GovCloud (US-East) | us-gov-east-1 | bedrock.us-gov-east-1.amazonaws.com<br>bedrock-fips.us-gov-east-1.amazonaws.com |"
		{BedrockControl, "us-gov-east-1", fips, "bedrock-fips.us-gov-east-1.amazonaws.com"},
		// "| Europe (Frankfurt) | eu-central-1 | bedrock.eu-central-1.amazonaws.com |"
		{BedrockControl, "eu-central-1", none, "bedrock.eu-central-1.amazonaws.com"},
		{BedrockControl, "eu-central-1", fips, ""},
		// "| US East (Ohio) | us-east-2 | bedrock-mantle.us-east-2.api.aws |": on the dual-stack domain, no FIPS host
		{BedrockMantle, "us-east-2", none, "bedrock-mantle.us-east-2.api.aws"},
		{BedrockMantle, "us-east-2", dual, "bedrock-mantle.us-east-2.api.aws"},
		{BedrockMantle, "us-east-2", fips, ""},
		{BedrockMantle, "us-east-2", both, ""},
		// "| US East (Ohio) | us-east-2 | sts.us-east-2.amazonaws.com <br /> sts-fips.us-east-2.api.aws <br /> sts.us-east-2.api.aws <br />
		// sts-fips.us-east-2.amazonaws.com |"
		{STS, "us-east-2", none, "sts.us-east-2.amazonaws.com"},
		{STS, "us-east-2", fips, "sts-fips.us-east-2.amazonaws.com"},
		{STS, "us-east-2", dual, "sts.us-east-2.api.aws"},
		{STS, "us-east-2", both, "sts-fips.us-east-2.api.aws"},
		// "| Canada West (Calgary) | ca-west-1 | sts.ca-west-1.amazonaws.com <br /> sts-fips.ca-west-1.amazonaws.com <br />
		// sts-fips.ca-west-1.api.aws <br /> sts.ca-west-1.api.aws |"
		{STS, "ca-west-1", both, "sts-fips.ca-west-1.api.aws"},
		// "| Europe (Ireland) | eu-west-1 | sts.eu-west-1.amazonaws.com <br /> sts.eu-west-1.api.aws |"
		{STS, "eu-west-1", none, "sts.eu-west-1.amazonaws.com"},
		{STS, "eu-west-1", dual, "sts.eu-west-1.api.aws"},
		{STS, "eu-west-1", fips, ""},
		{STS, "eu-west-1", both, ""},
		// "| AWS GovCloud (US-West) | us-gov-west-1 | sts.us-gov-west-1.amazonaws.com <br /> sts.us-gov-west-1.api.aws |", and the SDK's
		// "us-gov-west-1 (FIPSVariant): \"sts.us-gov-west-1.amazonaws.com\""
		{STS, "us-gov-west-1", none, "sts.us-gov-west-1.amazonaws.com"},
		{STS, "us-gov-west-1", fips, "sts.us-gov-west-1.amazonaws.com"},
		{STS, "us-gov-west-1", dual, "sts.us-gov-west-1.api.aws"},
		{STS, "us-gov-west-1", both, ""},
		// "| US East (N. Virginia) | us-east-1 | oidc.us-east-1.amazonaws.com <br /> oidc-fips.us-east-1.api.aws <br /> oidc.us-east-1.api.aws |"
		{SSOOIDC, "us-east-1", none, "oidc.us-east-1.amazonaws.com"},
		{SSOOIDC, "us-east-1", dual, "oidc.us-east-1.api.aws"},
		{SSOOIDC, "us-east-1", both, "oidc-fips.us-east-1.api.aws"},
		{SSOOIDC, "us-east-1", fips, ""},
		// "| AWS GovCloud (US-East) | us-gov-east-1 | oidc.us-gov-east-1.amazonaws.com <br /> oidc.us-gov-east-1.api.aws |"
		{SSOOIDC, "us-gov-east-1", dual, "oidc.us-gov-east-1.api.aws"},
		{SSOOIDC, "us-gov-east-1", fips, ""},
		// "us-east-1: \"portal.sso.us-east-1.amazonaws.com\"", "DualStackVariant: \"portal.sso.{region}.api.aws\"",
		// "FIPSVariant | DualStackVariant: \"portal.sso-fips.{region}.api.aws\""
		{SSO, "us-east-1", none, "portal.sso.us-east-1.amazonaws.com"},
		{SSO, "us-east-1", dual, "portal.sso.us-east-1.api.aws"},
		{SSO, "us-east-1", both, "portal.sso-fips.us-east-1.api.aws"},
		{SSO, "us-east-1", fips, ""},
		{SSO, "eu-west-1", both, ""},
		// docs.amazonaws.cn/en_us/general/latest/gr/endpoints-Beijing.html: "sts.cn-north-1.amazonaws.com.cn <br />
		// sts.cn-north-1.api.amazonwebservices.com.cn", "portal.sso.cn-north-1.amazonaws.com.cn <br />
		// portal.sso.cn-north-1.api.amazonwebservices.com.cn", no FIPS host and no Bedrock row
		{STS, "cn-north-1", none, "sts.cn-north-1.amazonaws.com.cn"},
		{STS, "cn-north-1", dual, "sts.cn-north-1.api.amazonwebservices.com.cn"},
		{STS, "cn-north-1", fips, ""},
		{SSO, "cn-north-1", none, "portal.sso.cn-north-1.amazonaws.com.cn"},
		{SSO, "cn-north-1", dual, "portal.sso.cn-north-1.api.amazonwebservices.com.cn"},
		{BedrockControl, "cn-north-1", fips, ""},
		{BedrockControl, "cn-north-1", dual, ""},
		// .../endpoints-Ningxia.html: "oidc.cn-northwest-1.amazonaws.com.cn" and "oidc.cn-northwest-1.api.amazonwebservices.com.cn"
		{SSOOIDC, "cn-northwest-1", none, "oidc.cn-northwest-1.amazonaws.com.cn"},
		{SSOOIDC, "cn-northwest-1", dual, "oidc.cn-northwest-1.api.amazonwebservices.com.cn"},
		{SSOOIDC, "cn-northwest-1", both, ""},
	}
	for _, c := range cases {
		at, err := Resolve(c.service, c.region, Choice{Variant: c.asked}, "", "")
		name := c.service.Title + " in " + c.region + " asking for the " + c.asked.String()
		if c.host == "" {
			refused, ok := errors.AsType[*EndpointError](err)
			if !ok {
				t.Errorf("%s: got %q and %v, want a refusal", name, at.URL, err)
				continue
			}
			if text := refused.Error(); !strings.Contains(text, c.region) || !strings.Contains(text, c.service.Title) {
				t.Errorf("%s: the refusal %q does not name the region and the service", name, text)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if at.URL != "https://"+c.host || at.Region != c.region || at.Variant != c.asked {
			t.Errorf("%s: got %s in %s as a %s, want https://%s", name, at.URL, at.Region, at.Variant, c.host)
		}
		// A region whose hosts differ from the pattern, GovCloud's STS, has one host that is both ordinary and FIPS, read back as FIPS
		region, variant, ok := c.service.Owns(at.URL)
		if _, overridden := c.service.Hosts[c.region]; !ok || region != c.region || !overridden && variant.FIPS != c.asked.FIPS {
			t.Errorf("%s: %s is not read back as the service's host in its region", name, at.URL)
		}
		if c.service.Prefix != "portal.sso" && c.service.Prefix != "oidc" && c.service.Prefix != "sts" {
			if region := EndpointRegion(at.URL); region != c.region {
				t.Errorf("%s: EndpointRegion(%s) is %q", name, at.URL, region)
			}
		}
	}
}

// A region that is not an AWS region name never becomes part of a host a request goes to: Resolve refuses it with and without a configured
// address, a chain with a configured endpoint refuses it, and the hosts of every service, Bedrock's control plane and Mantle among them,
// are empty for it. A region name still builds its hosts
func TestRegionsStayOutOfHosts(t *testing.T) {
	variants := []Variant{{}, {FIPS: true}, {DualStack: true}, {FIPS: true, DualStack: true}}
	dir := t.TempDir()
	variables := map[string]string{"AWS_ENDPOINT_URL": "https://all.example.test", "AWS_CONFIG_FILE": filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials")}
	for _, region := range []string{"x.evil.test/", "evil.test#", "us-east-1.evil.test", "us-east-1/", "us-east-1@evil.test", "us-east-1:8443",
		"us-east-1?x=", "us-east-1#x", `us-east-1\evil.test`, "US-EAST-1", "-us-east-1", "us-east-1-", "us east 1", "us_east_1", "us-éast-1",
		"us-east-1\x00", "us-east-1\r\nHost: evil.test", "."} {
		for _, configured := range []string{"", "https://vpce-1.bedrock-runtime.us-east-1.vpce.amazonaws.com"} {
			at, err := Resolve(BedrockRuntime, region, Choice{}, configured, "the provider's Base URL")
			if err == nil || at.URL != "" || !strings.Contains(err.Error(), "is not an AWS region such as us-east-1.") {
				t.Errorf("the region %q with the address %q gave %q and %v", region, configured, at.URL, err)
			}
		}
		chain := NewChain(Options{NoIMDS: true, Lookup: func(name string) (string, bool) { value, ok := variables[name]; return value, ok }})
		if at, err := chain.Endpoint(BedrockControl, region); err == nil || at.URL != "" {
			t.Errorf("a chain with a configured endpoint took the region %q as %q", region, at.URL)
		}
		for _, address := range []string{ControlURL(region), MantleURL(region)} {
			if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
				t.Errorf("the region %q gave the address %s", region, address)
			}
		}
		for _, service := range []Service{BedrockRuntime, BedrockControl, BedrockMantle, STS, SSO, SSOOIDC} {
			for _, v := range variants {
				if host := service.host(region, v); host != "" {
					t.Errorf("the region %q gave %s the host %s", region, service.Title, host)
				}
			}
		}
	}
	if ControlURL("eu-west-1") != "https://bedrock.eu-west-1.amazonaws.com" || MantleURL("us-east-2") != "https://bedrock-mantle.us-east-2.api.aws/openai/v1" {
		t.Errorf("a region name gave %s and %s", ControlURL("eu-west-1"), MantleURL("us-east-2"))
	}
	if at, err := Resolve(BedrockRuntime, " us-east-1 ", Choice{}, "https://vpce-1.example.test/", "the provider's Base URL"); err != nil ||
		at.URL != "https://vpce-1.example.test" || at.Region != "us-east-1" {
		t.Errorf("a configured address with a region name gave %q in %q and %v", at.URL, at.Region, err)
	}
	if at, err := Resolve(BedrockRuntime, "", Choice{}, "https://vpce-1.example.test", "the provider's Base URL"); err != nil || at.URL != "https://vpce-1.example.test" {
		t.Errorf("a configured address without a region gave %q and %v", at.URL, err)
	}
}

// The ask read as AWS orders it (the client's own switch, then the variable, then the AWS profile), a configured endpoint winning over
// both in AWS's order, the legacy global STS host only without FIPS and dual-stack, and the region a FIPS host is signed for
func TestChoice(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("[default]\nuse_fips_endpoint = true\n\n[profile vpc]\nservices = private\n\n"+
		"[services private]\nbedrock_runtime =\n  endpoint_url = https://vpce-1.bedrock-runtime.us-east-1.vpce.amazonaws.com\n\n"+
		"[profile odd]\nuse_dualstack_endpoint = yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chain := func(profile string, own *bool, env map[string]string) *Chain {
		variables := map[string]string{"AWS_CONFIG_FILE": config, "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials")}
		for name, value := range env {
			variables[name] = value
		}
		return NewChain(Options{Profile: profile, FIPS: own, Switch: "AWS Bedrock's settings", NoIMDS: true,
			Lookup: func(name string) (string, bool) { v, ok := variables[name]; return v, ok }})
	}
	off := false
	cases := []struct {
		name    string
		chain   *Chain
		service Service
		region  string
		url     string
		from    string
		fips    bool
	}{
		{"the AWS profile asks for FIPS", chain("", nil, nil), BedrockRuntime, "us-east-1", "https://bedrock-runtime-fips.us-east-1.amazonaws.com",
			"use_fips_endpoint of the AWS profile default", true},
		{"the variable is read over the profile", chain("", nil, map[string]string{"AWS_USE_FIPS_ENDPOINT": "FALSE"}), BedrockRuntime, "us-east-1",
			"https://bedrock-runtime.us-east-1.amazonaws.com", "AWS_USE_FIPS_ENDPOINT", false},
		{"the client's switch is read over the variable", chain("", &off, map[string]string{"AWS_USE_FIPS_ENDPOINT": "true"}), BedrockControl,
			"us-east-1", "https://bedrock.us-east-1.amazonaws.com", "AWS Bedrock's settings", false},
		{"the service's variable wins over FIPS", chain("", nil, map[string]string{"AWS_ENDPOINT_URL_BEDROCK_RUNTIME": "https://bedrock.example/",
			"AWS_ENDPOINT_URL": "https://all.example"}), BedrockRuntime, "eu-west-1", "https://bedrock.example", "use_fips_endpoint of the AWS profile default", true},
		{"the global variable serves a service with none of its own", chain("", nil, map[string]string{"AWS_ENDPOINT_URL": "https://all.example"}),
			BedrockControl, "eu-west-1", "https://all.example", "use_fips_endpoint of the AWS profile default", true},
		{"configured endpoints ignored", chain("", nil, map[string]string{"AWS_ENDPOINT_URL": "https://all.example",
			"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "true"}), BedrockControl, "us-gov-west-1", "https://bedrock-fips.us-gov-west-1.amazonaws.com",
			"use_fips_endpoint of the AWS profile default", true},
		{"a services section of the profile", chain("vpc", nil, nil), BedrockRuntime, "us-east-1",
			"https://vpce-1.bedrock-runtime.us-east-1.vpce.amazonaws.com", "", false},
	}
	for _, c := range cases {
		choice, err := c.chain.Choice()
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if choice.FIPS != c.fips || choice.FIPSFrom != c.from {
			t.Errorf("%s: FIPS %v from %q, want %v from %q", c.name, choice.FIPS, choice.FIPSFrom, c.fips, c.from)
		}
		at, err := c.chain.Endpoint(c.service, c.region)
		if err != nil || at.URL != c.url {
			t.Errorf("%s: got %q and %v, want %s", c.name, at.URL, err, c.url)
		}
	}
	if _, err := chain("odd", nil, nil).Choice(); err == nil || !strings.Contains(err.Error(), "use_dualstack_endpoint of the AWS profile odd") {
		t.Errorf("a switch of yes was read without a refusal naming where: %v", err)
	}
	if _, err := chain("", nil, map[string]string{"AWS_USE_FIPS_ENDPOINT": "1"}).Choice(); err == nil {
		t.Errorf("AWS_USE_FIPS_ENDPOINT=1 was read without a refusal")
	}
	if _, err := chain("", nil, map[string]string{"AWS_ENDPOINT_URL_BEDROCK_RUNTIME": "localhost:4566"}).Endpoint(BedrockRuntime, "us-east-1"); err == nil {
		t.Errorf("an address with no scheme was taken")
	}
	legacy := chain("", &off, nil)
	if at, err := legacy.STS(); err != nil || at.URL != "https://sts.amazonaws.com" || at.Region != "us-east-1" {
		t.Errorf("STS with no region: got %q in %q and %v, want the global host signed for us-east-1", at.URL, at.Region, err)
	}
	on := true
	if at, err := chain("", &on, nil).STS(); err != nil || at.URL != "https://sts-fips.us-east-1.amazonaws.com" {
		t.Errorf("STS with no region under FIPS: got %q and %v, want the FIPS host of us-east-1", at.URL, err)
	}
	if at, err := chain("", nil, map[string]string{"AWS_DEFAULT_REGION": "eu-west-1", "AWS_USE_DUALSTACK_ENDPOINT": "true",
		"AWS_USE_FIPS_ENDPOINT": "false"}).STS(); err != nil || at.URL != "https://sts.eu-west-1.api.aws" {
		t.Errorf("STS of eu-west-1 under dual-stack: got %q and %v", at.URL, err)
	}
	request, _ := http.NewRequest(http.MethodPost, "https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com/model/m/converse", nil)
	signer := Signer(static{Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}}, "bedrock", "us-east-1")
	if err := signer(request, nil); err != nil {
		t.Fatal(err)
	}
	if auth := request.Header.Get("Authorization"); !strings.Contains(auth, "/us-gov-west-1/bedrock/aws4_request") {
		t.Errorf("a request to the FIPS host of us-gov-west-1 was signed as %q", auth)
	}
}
