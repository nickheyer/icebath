package config

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
)

// TestEndpoints verifies the published Bedrock host names and variant refusals across regions, and that each host gives back its region.
func TestEndpoints(t *testing.T) {
	none, fips, dual, both := aws.Variant{}, aws.Variant{FIPS: true}, aws.Variant{DualStack: true}, aws.Variant{FIPS: true, DualStack: true}
	cases := []struct {
		service aws.Service
		region  string
		asked   aws.Variant
		host    string
	}{
		// "| US East (N. Virginia) | us-east-1 | bedrock-runtime.us-east-1.amazonaws.com<br>bedrock-runtime-fips.us-east-1.amazonaws.com |"
		{Runtime, "us-east-1", none, "bedrock-runtime.us-east-1.amazonaws.com"},
		{Runtime, "us-east-1", fips, "bedrock-runtime-fips.us-east-1.amazonaws.com"},
		{Runtime, "us-east-1", dual, ""},
		{Runtime, "us-east-1", both, ""},
		// "| US East (Ohio) | us-east-2 | bedrock-runtime.us-east-2.amazonaws.com<br>bedrock-runtime-fips.us-east-2.amazonaws.com |"
		{Runtime, "us-east-2", fips, "bedrock-runtime-fips.us-east-2.amazonaws.com"},
		// "| US West (Oregon) | us-west-2 | bedrock-runtime.us-west-2.amazonaws.com<br>bedrock-runtime-fips.us-west-2.amazonaws.com |"
		{Runtime, "us-west-2", fips, "bedrock-runtime-fips.us-west-2.amazonaws.com"},
		// "| Canada (Central) | ca-central-1 | bedrock-runtime.ca-central-1.amazonaws.com<br>bedrock-runtime-fips.ca-central-1.amazonaws.com |"
		{Runtime, "ca-central-1", fips, "bedrock-runtime-fips.ca-central-1.amazonaws.com"},
		// "| AWS GovCloud (US-West) | us-gov-west-1 | bedrock-runtime.us-gov-west-1.amazonaws.com<br>bedrock-runtime-fips.us-gov-west-1.amazonaws.com |"
		{Runtime, "us-gov-west-1", none, "bedrock-runtime.us-gov-west-1.amazonaws.com"},
		{Runtime, "us-gov-west-1", fips, "bedrock-runtime-fips.us-gov-west-1.amazonaws.com"},
		{Runtime, "us-gov-west-1", dual, ""},
		// "| AWS GovCloud (US-East) | us-gov-east-1 | bedrock-runtime.us-gov-east-1.amazonaws.com<br>bedrock-runtime-fips.us-gov-east-1.amazonaws.com |"
		{Runtime, "us-gov-east-1", fips, "bedrock-runtime-fips.us-gov-east-1.amazonaws.com"},
		// "| Europe (Ireland) | eu-west-1 | bedrock-runtime.eu-west-1.amazonaws.com |"
		{Runtime, "eu-west-1", none, "bedrock-runtime.eu-west-1.amazonaws.com"},
		{Runtime, "eu-west-1", fips, ""},
		{Runtime, "eu-west-1", dual, ""},
		{Runtime, "eu-west-1", both, ""},
		// Runtime has no us-west-1 FIPS endpoint even though the control plane does.
		{Runtime, "us-west-1", fips, ""},
		// aws-cn: "Variant 0: \"bedrock-runtime.{region}.amazonaws.com.cn\""
		{Runtime, "cn-north-1", none, "bedrock-runtime.cn-north-1.amazonaws.com.cn"},
		{Runtime, "cn-north-1", fips, ""},
		// "| US East (N. Virginia) | us-east-1 | bedrock.us-east-1.amazonaws.com<br>bedrock-fips.us-east-1.amazonaws.com |"
		{Control, "us-east-1", none, "bedrock.us-east-1.amazonaws.com"},
		{Control, "us-east-1", fips, "bedrock-fips.us-east-1.amazonaws.com"},
		{Control, "us-east-1", dual, ""},
		{Control, "us-east-1", both, ""},
		// "| US West (N. California) | us-west-1 | bedrock.us-west-1.amazonaws.com<br>bedrock-fips.us-west-1.amazonaws.com |"
		{Control, "us-west-1", fips, "bedrock-fips.us-west-1.amazonaws.com"},
		// "| Canada West (Calgary) | ca-west-1 | bedrock.ca-west-1.amazonaws.com<br>bedrock-fips.ca-west-1.amazonaws.com |"
		{Control, "ca-west-1", fips, "bedrock-fips.ca-west-1.amazonaws.com"},
		// "| AWS GovCloud (US-East) | us-gov-east-1 | bedrock.us-gov-east-1.amazonaws.com<br>bedrock-fips.us-gov-east-1.amazonaws.com |"
		{Control, "us-gov-east-1", fips, "bedrock-fips.us-gov-east-1.amazonaws.com"},
		// "| Europe (Frankfurt) | eu-central-1 | bedrock.eu-central-1.amazonaws.com |"
		{Control, "eu-central-1", none, "bedrock.eu-central-1.amazonaws.com"},
		{Control, "eu-central-1", fips, ""},
		// China publishes no Bedrock FIPS or dual-stack host.
		{Control, "cn-north-1", fips, ""},
		{Control, "cn-north-1", dual, ""},
		// "| US East (Ohio) | us-east-2 | bedrock-mantle.us-east-2.api.aws |": dual-stack domain with no FIPS endpoint.
		{Mantle, "us-east-2", none, "bedrock-mantle.us-east-2.api.aws"},
		{Mantle, "us-east-2", dual, "bedrock-mantle.us-east-2.api.aws"},
		{Mantle, "us-east-2", fips, ""},
		{Mantle, "us-east-2", both, ""},
	}
	for _, c := range cases {
		at, err := aws.Resolve(c.service, c.region, aws.Choice{Variant: c.asked}, "", "")
		name := c.service.Title + " in " + c.region + " asking for the " + c.asked.String()
		if c.host == "" {
			refused, ok := errors.AsType[*aws.EndpointError](err)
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
		if region, variant, ok := c.service.Owns(at.URL); !ok || region != c.region || variant.FIPS != c.asked.FIPS {
			t.Errorf("%s: %s did not resolve back to service region", name, at.URL)
		}
		if region := RegionOf(at.URL); region != c.region {
			t.Errorf("%s: RegionOf(%s) = %q", name, at.URL, region)
		}
	}
}

// TestAddresses verifies the region read from Bedrock and VPC endpoint hosts, and that invalid regions never reach a host name.
func TestAddresses(t *testing.T) {
	for address, want := range map[string]string{
		"https://vpce-1.bedrock-runtime.us-east-1.vpce.amazonaws.com": "us-east-1",
		"bedrock-runtime-fips.us-gov-west-1.amazonaws.com:443":        "us-gov-west-1",
		"https://BEDROCK.eu-west-1.amazonaws.com./":                   "eu-west-1",
		"https://proxy.example.test/bedrock-runtime.us-east-1":        "",
		"https://runtime.example.test":                                "",
	} {
		if got := RegionOf(address); got != want {
			t.Errorf("RegionOf(%q) = %q, want %q", address, got, want)
		}
	}
	for _, region := range []string{"x.evil.test/", "us-east-1.evil.test", "us-east-1:8443", "US-EAST-1", "us east 1", "."} {
		for _, address := range []string{ControlURL(region), MantleURL(region)} {
			if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
				t.Errorf("invalid region %q produced URL %s", region, address)
			}
		}
	}
	if ControlURL("eu-west-1") != "https://bedrock.eu-west-1.amazonaws.com" || MantleURL("us-east-2") != "https://bedrock-mantle.us-east-2.api.aws/openai/v1" {
		t.Errorf("unexpected URLs: %s and %s", ControlURL("eu-west-1"), MantleURL("us-east-2"))
	}
}
