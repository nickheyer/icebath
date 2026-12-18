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

// TestEndpoints verifies published AWS hostnames and variant rejections across regions for STS and IAM Identity Center.
func TestEndpoints(t *testing.T) {
	none, fips, dual, both := Variant{}, Variant{FIPS: true}, Variant{DualStack: true}, Variant{FIPS: true, DualStack: true}
	cases := []struct {
		service Service
		region  string
		asked   Variant
		host    string
	}{
		// "| US East (Ohio) | us-east-2 | sts.us-east-2.amazonaws.com <br /> sts-fips.us-east-2.api.aws <br /> sts.us-east-2.api.aws <br />
		// sts-fips.us-east-2.amazonaws.com |"
		{STS(), "us-east-2", none, "sts.us-east-2.amazonaws.com"},
		{STS(), "us-east-2", fips, "sts-fips.us-east-2.amazonaws.com"},
		{STS(), "us-east-2", dual, "sts.us-east-2.api.aws"},
		{STS(), "us-east-2", both, "sts-fips.us-east-2.api.aws"},
		// "| Canada West (Calgary) | ca-west-1 | sts.ca-west-1.amazonaws.com <br /> sts-fips.ca-west-1.amazonaws.com <br />
		// sts-fips.ca-west-1.api.aws <br /> sts.ca-west-1.api.aws |"
		{STS(), "ca-west-1", both, "sts-fips.ca-west-1.api.aws"},
		// "| Europe (Ireland) | eu-west-1 | sts.eu-west-1.amazonaws.com <br /> sts.eu-west-1.api.aws |"
		{STS(), "eu-west-1", none, "sts.eu-west-1.amazonaws.com"},
		{STS(), "eu-west-1", dual, "sts.eu-west-1.api.aws"},
		{STS(), "eu-west-1", fips, ""},
		{STS(), "eu-west-1", both, ""},
		// "| AWS GovCloud (US-West) | us-gov-west-1 | sts.us-gov-west-1.amazonaws.com <br /> sts.us-gov-west-1.api.aws |", and the SDK's
		// "us-gov-west-1 (FIPSVariant): \"sts.us-gov-west-1.amazonaws.com\""
		{STS(), "us-gov-west-1", none, "sts.us-gov-west-1.amazonaws.com"},
		{STS(), "us-gov-west-1", fips, "sts.us-gov-west-1.amazonaws.com"},
		{STS(), "us-gov-west-1", dual, "sts.us-gov-west-1.api.aws"},
		{STS(), "us-gov-west-1", both, ""},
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
		// portal.sso.cn-north-1.api.amazonwebservices.com.cn", and no FIPS host
		{STS(), "cn-north-1", none, "sts.cn-north-1.amazonaws.com.cn"},
		{STS(), "cn-north-1", dual, "sts.cn-north-1.api.amazonwebservices.com.cn"},
		{STS(), "cn-north-1", fips, ""},
		{SSO, "cn-north-1", none, "portal.sso.cn-north-1.amazonaws.com.cn"},
		{SSO, "cn-north-1", dual, "portal.sso.cn-north-1.api.amazonwebservices.com.cn"},
		{sampleControl, "cn-north-1", fips, ""},
		{sampleControl, "cn-north-1", dual, ""},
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
				t.Errorf("%s: error %q missing region or service", name, text)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if at.URL != "https://"+c.host || at.Region != c.region || at.Variant != c.asked {
			t.Errorf("%s: got %s in %s (%s), want https://%s", name, at.URL, at.Region, at.Variant, c.host)
		}
		// GovCloud STS shares one hostname for standard and FIPS endpoints, parsed back as FIPS.
		region, variant, ok := c.service.Owns(at.URL)
		if _, overridden := c.service.Hosts[c.region]; !ok || region != c.region || !overridden && variant.FIPS != c.asked.FIPS {
			t.Errorf("%s: %s did not resolve back to service region", name, at.URL)
		}
	}
}

// Made-up regional services for the generic resolution tests: a runtime and a control plane with FIPS hosts in a few regions and no
// dual-stack hosts, and a service whose standard hosts are dual-stack.
var (
	sample = Service{ID: "sample_runtime", Title: "Sample Runtime", Prefix: "sample-runtime", FIPSPrefix: "sample-runtime-fips",
		FIPS: []string{"us-east-1", "us-gov-west-1"}}
	sampleControl = Service{ID: "sample", Title: "Sample control plane", Prefix: "sample", FIPSPrefix: "sample-fips",
		FIPS: []string{"us-east-1", "us-gov-west-1"}}
	sampleStacked = Service{Title: "Sample stacked", Prefix: "sample-stacked", FIPSPrefix: "sample-stacked-fips", Stacked: true}
)

// TestRegionsStayOutOfHosts ensures invalid AWS region strings are rejected before building or signing hostnames.
func TestRegionsStayOutOfHosts(t *testing.T) {
	variants := []Variant{{}, {FIPS: true}, {DualStack: true}, {FIPS: true, DualStack: true}}
	dir := t.TempDir()
	variables := map[string]string{"AWS_ENDPOINT_URL": "https://all.example.test", "AWS_CONFIG_FILE": filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials")}
	for _, region := range []string{"x.evil.test/", "evil.test#", "us-east-1.evil.test", "us-east-1/", "us-east-1@evil.test", "us-east-1:8443",
		"us-east-1?x=", "us-east-1#x", `us-east-1\evil.test`, "US-EAST-1", "-us-east-1", "us-east-1-", "us east 1", "us_east_1", "us-éast-1",
		"us-east-1\x00", "us-east-1\r\nHost: evil.test", "."} {
		for _, configured := range []string{"", "https://vpce-1.sample-runtime.us-east-1.vpce.amazonaws.com"} {
			at, err := Resolve(sample, region, Choice{}, configured, "the provider's Base URL")
			if err == nil || at.URL != "" || !strings.Contains(err.Error(), "is not an AWS region such as us-east-1.") {
				t.Errorf("region %q with configured %q gave %q, err=%v", region, configured, at.URL, err)
			}
		}
		chain := NewChain(Options{NoIMDS: true, Lookup: func(name string) (string, bool) { value, ok := variables[name]; return value, ok }})
		if at, err := chain.Endpoint(sampleControl, region); err == nil || at.URL != "" {
			t.Errorf("chain accepted invalid region %q as %q", region, at.URL)
		}
		for _, address := range []string{Published(sampleControl, region), Published(sampleStacked, region)} {
			if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
				t.Errorf("invalid region %q produced URL %s", region, address)
			}
		}
		for _, service := range []Service{sample, sampleControl, sampleStacked, STS(), SSO, SSOOIDC} {
			for _, v := range variants {
				if host := service.host(region, v); host != "" {
					t.Errorf("invalid region %q produced %s host %s", region, service.Title, host)
				}
			}
		}
	}
	if Published(sampleControl, "eu-west-1") != "https://sample.eu-west-1.amazonaws.com" ||
		Published(sampleStacked, "us-east-2") != "https://sample-stacked.us-east-2.api.aws" {
		t.Errorf("unexpected URLs: %s and %s", Published(sampleControl, "eu-west-1"), Published(sampleStacked, "us-east-2"))
	}
	if at, err := Resolve(sample, " us-east-1 ", Choice{}, "https://vpce-1.example.test/", "the provider's Base URL"); err != nil ||
		at.URL != "https://vpce-1.example.test" || at.Region != "us-east-1" {
		t.Errorf("configured endpoint with region gave %q in %q, err=%v", at.URL, at.Region, err)
	}
	if at, err := Resolve(sample, "", Choice{}, "https://vpce-1.example.test", "the provider's Base URL"); err != nil || at.URL != "https://vpce-1.example.test" {
		t.Errorf("configured endpoint without region gave %q, err=%v", at.URL, err)
	}
}

// TestChoice verifies precedence for FIPS/dual-stack flags, custom endpoints, legacy global STS, and SigV4 region overrides.
func TestChoice(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("[default]\nuse_fips_endpoint = true\n\n[profile vpc]\nservices = private\n\n"+
		"[services private]\nsample_runtime =\n  endpoint_url = https://vpce-1.sample-runtime.us-east-1.vpce.amazonaws.com\n\n"+
		"[profile odd]\nuse_dualstack_endpoint = yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chain := func(profile string, own *bool, env map[string]string) *Chain {
		variables := map[string]string{"AWS_CONFIG_FILE": config, "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials")}
		for name, value := range env {
			variables[name] = value
		}
		return NewChain(Options{Profile: profile, FIPS: own, Switch: "the provider's settings", NoIMDS: true,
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
		{"AWS profile enables FIPS", chain("", nil, nil), sample, "us-east-1", "https://sample-runtime-fips.us-east-1.amazonaws.com",
			"use_fips_endpoint in AWS profile default", true},
		{"env overrides profile", chain("", nil, map[string]string{"AWS_USE_FIPS_ENDPOINT": "FALSE"}), sample, "us-east-1",
			"https://sample-runtime.us-east-1.amazonaws.com", "AWS_USE_FIPS_ENDPOINT", false},
		{"client flag overrides env", chain("", &off, map[string]string{"AWS_USE_FIPS_ENDPOINT": "true"}), sampleControl,
			"us-east-1", "https://sample.us-east-1.amazonaws.com", "the provider's settings", false},
		{"service endpoint env overrides FIPS", chain("", nil, map[string]string{"AWS_ENDPOINT_URL_SAMPLE_RUNTIME": "https://sample.example/",
			"AWS_ENDPOINT_URL": "https://all.example"}), sample, "eu-west-1", "https://sample.example", "use_fips_endpoint in AWS profile default", true},
		{"global endpoint env applies", chain("", nil, map[string]string{"AWS_ENDPOINT_URL": "https://all.example"}),
			sampleControl, "eu-west-1", "https://all.example", "use_fips_endpoint in AWS profile default", true},
		{"configured endpoints ignored", chain("", nil, map[string]string{"AWS_ENDPOINT_URL": "https://all.example",
			"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "true"}), sampleControl, "us-gov-west-1", "https://sample-fips.us-gov-west-1.amazonaws.com",
			"use_fips_endpoint in AWS profile default", true},
		{"profile services section", chain("vpc", nil, nil), sample, "us-east-1",
			"https://vpce-1.sample-runtime.us-east-1.vpce.amazonaws.com", "", false},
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
			t.Errorf("%s: got %q, err=%v, want %s", c.name, at.URL, err, c.url)
		}
	}
	if _, err := chain("odd", nil, nil).Choice(); err == nil || !strings.Contains(err.Error(), "use_dualstack_endpoint in AWS profile odd") {
		t.Errorf("expected error naming use_dualstack_endpoint source, got %v", err)
	}
	if _, err := chain("", nil, map[string]string{"AWS_USE_FIPS_ENDPOINT": "1"}).Choice(); err == nil {
		t.Errorf("expected error for AWS_USE_FIPS_ENDPOINT=1")
	}
	if _, err := chain("", nil, map[string]string{"AWS_ENDPOINT_URL_SAMPLE_RUNTIME": "localhost:4566"}).Endpoint(sample, "us-east-1"); err == nil {
		t.Errorf("expected error for URL without scheme")
	}
	legacy := chain("", &off, nil)
	if at, err := legacy.STS(); err != nil || at.URL != "https://sts.amazonaws.com" || at.Region != "us-east-1" {
		t.Errorf("STS without region: got %q in %q, err=%v, want global host signed for us-east-1", at.URL, at.Region, err)
	}
	on := true
	if at, err := chain("", &on, nil).STS(); err != nil || at.URL != "https://sts-fips.us-east-1.amazonaws.com" {
		t.Errorf("STS without region under FIPS: got %q, err=%v, want us-east-1 FIPS host", at.URL, err)
	}
	if at, err := chain("", nil, map[string]string{"AWS_DEFAULT_REGION": "eu-west-1", "AWS_USE_DUALSTACK_ENDPOINT": "true",
		"AWS_USE_FIPS_ENDPOINT": "false"}).STS(); err != nil || at.URL != "https://sts.eu-west-1.api.aws" {
		t.Errorf("STS eu-west-1 dual-stack: got %q, err=%v", at.URL, err)
	}
	request, _ := http.NewRequest(http.MethodPost, "https://sample-runtime-fips.us-gov-west-1.amazonaws.com/model/m/converse", nil)
	named := func(host string) string {
		region, _, _ := sample.Owns(host)
		return region
	}
	signer := Signer(static{Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}}, "sample", "us-east-1", named)
	if err := signer(request, nil); err != nil {
		t.Fatal(err)
	}
	if auth := request.Header.Get("Authorization"); !strings.Contains(auth, "/us-gov-west-1/sample/aws4_request") {
		t.Errorf("us-gov-west-1 FIPS request signed with unexpected scope %q", auth)
	}
}
