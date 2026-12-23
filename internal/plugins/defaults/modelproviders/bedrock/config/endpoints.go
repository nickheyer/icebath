package config

import (
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Runtime describes the Bedrock Runtime service and its FIPS regions. It publishes no dual-stack hosts.
var Runtime = aws.Service{ID: "bedrock_runtime", Title: "Bedrock Runtime", Prefix: "bedrock-runtime", FIPSPrefix: "bedrock-runtime-fips",
	FIPS: []string{"us-east-1", "us-east-2", "us-west-2", "ca-central-1", "us-gov-east-1", "us-gov-west-1"}}

// Control describes the Bedrock control plane and its FIPS regions. It publishes no dual-stack hosts.
var Control = aws.Service{ID: "bedrock", Title: "Bedrock control plane", Prefix: "bedrock", FIPSPrefix: "bedrock-fips",
	FIPS: []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1", "us-gov-east-1", "us-gov-west-1"}}

// Mantle describes Bedrock Mantle, which serves the Responses API on dual-stack hosts and has no FIPS host or custom address setting.
var Mantle = aws.Service{Title: "Bedrock Mantle", Prefix: "bedrock-mantle", FIPSPrefix: "bedrock-mantle-fips", Stacked: true}

// SigningName is the service name Bedrock requests are signed for.
const SigningName = "bedrock"

// DefaultRegion is the region Bedrock requests go to when neither the settings nor the address name one.
const DefaultRegion = "us-east-1"

// hostRegion matches the region in a Bedrock runtime, control plane, Mantle or VPC endpoint host name, compiled on first use.
var hostRegion = lazyRegexp(`(?:^|\.)bedrock(?:-runtime|-mantle)?(?:-fips)?\.([a-z]{2,4}(?:-[a-z]+)+-\d+)\.`)

// RegionOf returns the AWS region a Bedrock address or host name names, or empty when it names none.
func RegionOf(address string) string {
	if m := hostRegion().FindStringSubmatch(strings.ToLower(aws.HostOf(address)) + "."); m != nil {
		return m[1]
	}
	return ""
}

// ControlURL returns the standard address of the Bedrock control plane in region.
func ControlURL(region string) string {
	return aws.Published(Control, region)
}

// MantleURL returns the base URL of the Responses API Bedrock Mantle serves in region.
func MantleURL(region string) string {
	return aws.Published(Mantle, region) + "/openai/v1"
}
