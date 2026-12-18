package aws

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Partition defines an AWS partition's DNS suffixes and matching region pattern.
type Partition struct {
	Name            string
	DNSSuffix       string
	DualStackSuffix string
	// Pattern matching the partition's region names, compiled on first use
	regions func() *regexp.Regexp
}

// partitions lists AWS partitions with the standard "aws" partition last as the fallback.
var partitions = []Partition{
	{Name: "aws-cn", DNSSuffix: "amazonaws.com.cn", DualStackSuffix: "api.amazonwebservices.com.cn", regions: lazyRegexp(`^cn-\w+-\d+$`)},
	{Name: "aws-us-gov", DNSSuffix: "amazonaws.com", DualStackSuffix: "api.aws", regions: lazyRegexp(`^us-gov-\w+-\d+$`)},
	{Name: "aws-iso", DNSSuffix: "c2s.ic.gov", DualStackSuffix: "api.aws.ic.gov", regions: lazyRegexp(`^us-iso-\w+-\d+$`)},
	{Name: "aws-iso-b", DNSSuffix: "sc2s.sgov.gov", DualStackSuffix: "api.aws.scloud", regions: lazyRegexp(`^us-isob-\w+-\d+$`)},
	{Name: "aws-iso-e", DNSSuffix: "cloud.adc-e.uk", DualStackSuffix: "api.cloud-aws.adc-e.uk", regions: lazyRegexp(`^eu-isoe-\w+-\d+$`)},
	{Name: "aws-iso-f", DNSSuffix: "csp.hci.ic.gov", DualStackSuffix: "api.aws.hci.ic.gov", regions: lazyRegexp(`^us-isof-\w+-\d+$`)},
	{Name: "aws-eusc", DNSSuffix: "amazonaws.eu", DualStackSuffix: "api.amazonwebservices.eu", regions: lazyRegexp(`^eusc-(de)-\w+-\d+$`)},
	{Name: "aws", DNSSuffix: "amazonaws.com", DualStackSuffix: "api.aws", regions: lazyRegexp(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`)},
}

// PartitionOf returns the AWS partition matching region, falling back to the standard "aws" partition.
func PartitionOf(region string) Partition {
	for _, p := range partitions {
		if p.regions().MatchString(region) {
			return p
		}
	}
	return partitions[len(partitions)-1]
}

// Suffix returns the standard DNS suffix for region's partition.
func Suffix(region string) string {
	return PartitionOf(region).DNSSuffix
}

// Domain reports whether host belongs to any AWS partition's standard or dual-stack DNS domain.
func Domain(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, p := range partitions {
		for _, suffix := range []string{p.DNSSuffix, p.DualStackSuffix} {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return true
			}
		}
	}
	return false
}

// Variant selects optional FIPS or dual-stack AWS endpoint hostnames.
type Variant struct {
	FIPS, DualStack bool
}

// String returns a human-readable label for the endpoint variant.
func (v Variant) String() string {
	switch {
	case v.FIPS && v.DualStack:
		return "dual-stack FIPS host"
	case v.FIPS:
		return "FIPS host"
	case v.DualStack:
		return "dual-stack host"
	}
	return "standard host"
}

// Choice records requested FIPS/dual-stack options and the configuration sources that set them.
type Choice struct {
	Variant
	FIPSFrom, DualStackFrom string
}

// Service describes an AWS service's host prefixes and supported endpoint variants per region.
type Service struct {
	// Environment suffix and AWS config services key (e.g., sso_oidc), or empty if unconfigurable.
	ID string
	// Human-readable service name for error messages.
	Title string
	// Subdomain prefixes for standard and FIPS endpoints.
	Prefix, FIPSPrefix string
	// True when standard endpoints already use the dual-stack domain.
	Stacked bool
	// Regions supporting FIPS, dual-stack, or combined FIPS+dual-stack endpoints.
	FIPS, DualStack, Both []string
	// Per-region host overrides for exceptions to the naming pattern (e.g., GovCloud STS FIPS).
	Hosts map[string]map[Variant]string
}

// Variable returns the AWS_ENDPOINT_URL_* environment variable name for s, or "".
func (s Service) Variable() string {
	if s.ID == "" {
		return ""
	}
	return "AWS_ENDPOINT_URL_" + strings.ToUpper(s.ID)
}

// Publishes reports whether AWS publishes the given endpoint variant for s in region.
func (s Service) Publishes(region string, v Variant) bool {
	if _, ok := s.Hosts[region][v]; ok {
		return true
	}
	switch {
	case v.FIPS && v.DualStack:
		return slices.Contains(s.Both, region) || s.Stacked && slices.Contains(s.FIPS, region)
	case v.FIPS:
		return slices.Contains(s.FIPS, region)
	case v.DualStack:
		return s.Stacked || slices.Contains(s.DualStack, region)
	}
	return true
}

// host constructs the service hostname for region and variant, or "" if region is not a valid AWS region name.
func (s Service) host(region string, v Variant) string {
	if !regionName().MatchString(region) {
		return ""
	}
	if host, ok := s.Hosts[region][v]; ok {
		return host
	}
	p := PartitionOf(region)
	prefix, suffix := s.Prefix, p.DNSSuffix
	if v.FIPS {
		prefix = s.FIPSPrefix
	}
	if v.DualStack || s.Stacked {
		suffix = p.DualStackSuffix
	}
	return prefix + "." + region + "." + suffix
}

// Owns parses region and endpoint variant if address matches a published AWS host for s.
// Explicit host overrides are checked first so exceptions like GovCloud STS resolve as FIPS.
func (s Service) Owns(address string) (string, Variant, bool) {
	host := strings.ToLower(HostOf(address))
	for region, hosts := range s.Hosts {
		for v, named := range hosts {
			if named == host {
				return region, v, true
			}
		}
	}
	for _, v := range []Variant{{}, {FIPS: true}, {DualStack: true}, {FIPS: true, DualStack: true}} {
		prefix := s.Prefix
		if v.FIPS {
			prefix = s.FIPSPrefix
		}
		rest, ok := strings.CutPrefix(host, prefix+".")
		if !ok {
			continue
		}
		region, _, _ := strings.Cut(rest, ".")
		if s.host(region, v) == host && s.Publishes(region, v) {
			return region, v, true
		}
	}
	return "", Variant{}, false
}

// HostOf returns the host name in address without scheme, port or trailing dot, in its original case, or empty when address does not
// parse.
func HostOf(address string) string {
	text := strings.TrimSpace(address)
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(parsed.Hostname(), ".")
}

// Endpoint holds a resolved AWS service URL and signing metadata.
type Endpoint struct {
	Service Service
	// Region used for SigV4 request signing.
	Region string
	// Resolved base URL without a trailing slash.
	URL string
	// Published AWS host variant, or zero for custom configured endpoints.
	Variant Variant
	// Source of a custom configured endpoint (e.g., AWS_ENDPOINT_URL_STS), or "" for published hosts.
	Configured string
}

// Host returns the hostname part of e.URL.
func (e Endpoint) Host() string {
	return HostOf(e.URL)
}

// Published returns the standard published address of service in region, which has no host when region is not an AWS region name.
func Published(service Service, region string) string {
	return "https://" + service.host(region, Variant{})
}

// EndpointError indicates that the requested endpoint variant is not published in the target region.
type EndpointError struct {
	Service Service
	Region  string
	Asked   Choice
}

func (e *EndpointError) Error() string {
	s, asked := e.Service, e.Asked
	if asked.FIPS && !asked.DualStack && s.Publishes(e.Region, Variant{FIPS: true, DualStack: true}) {
		return fmt.Sprintf("AWS publishes the %s FIPS endpoint in %s only as a dual-stack host (IPv4 and IPv6). %sEnable "+
			"dual-stack endpoints%s.", s.Title, e.Region, spaced(askedBy(asked, asked.Variant)), e.ways())
	}
	if asked.FIPS && asked.DualStack && s.Publishes(e.Region, Variant{FIPS: true}) {
		return fmt.Sprintf("AWS does not publish a dual-stack FIPS endpoint for %s in %s. %sDisable dual-stack endpoints to use "+
			"the FIPS host %s%s.", s.Title, e.Region, spaced(askedBy(asked, Variant{DualStack: true})), s.host(e.Region, Variant{FIPS: true}),
			e.ways())
	}
	// Report missing FIPS when the region has no FIPS host at all, otherwise report the requested variant.
	v := asked.Variant
	if v.FIPS && !s.Publishes(e.Region, Variant{FIPS: true}) {
		v.DualStack = false
	}
	text := fmt.Sprintf("AWS does not publish a %s for %s in %s, and icebath will not fall back to another host.", v, s.Title, e.Region)
	ways := []string{"disable " + words(v)}
	if regions := s.publishing(v); len(regions) > 0 {
		text += " Supported regions: " + strings.Join(regions, ", ") + "."
		ways = append([]string{"pick a supported region"}, ways...)
	}
	if variable := s.Variable(); variable != "" {
		ways = append(ways, "set "+variable+" to a custom URL")
	}
	if by := askedBy(asked, v); by != "" {
		text += " " + by
	}
	tail := ways[0]
	switch last := len(ways) - 1; {
	case last == 1:
		tail = ways[0] + " or " + ways[1]
	case last > 1:
		tail = strings.Join(ways[:last], ", ") + ", or " + ways[last]
	}
	return text + " " + strings.ToUpper(tail[:1]) + tail[1:] + "."
}

// publishing returns all regions where s supports variant v in declaration order.
func (s Service) publishing(v Variant) []string {
	var out []string
	add := func(regions []string) {
		for _, region := range regions {
			if !slices.Contains(out, region) && s.Publishes(region, v) {
				out = append(out, region)
			}
		}
	}
	add(s.FIPS)
	add(s.DualStack)
	add(s.Both)
	for region := range s.Hosts {
		if _, ok := s.Hosts[region][v]; ok && !slices.Contains(out, region) {
			out = append(out, region)
		}
	}
	return out
}

// ways returns the custom endpoint env var suggestion clause, or "".
func (e *EndpointError) ways() string {
	if variable := e.Service.Variable(); variable != "" {
		return ", or set " + variable + " to a custom URL"
	}
	return ""
}

// askedBy formats a sentence explaining where the requested endpoint options were configured.
func askedBy(asked Choice, v Variant) string {
	var from []string
	if v.FIPS && asked.FIPSFrom != "" {
		from = append(from, "FIPS was requested by "+asked.FIPSFrom)
	}
	if v.DualStack && asked.DualStackFrom != "" {
		from = append(from, "dual-stack was requested by "+asked.DualStackFrom)
	}
	if len(from) == 0 {
		return ""
	}
	text := strings.Join(from, ", and ")
	return strings.ToUpper(text[:1]) + text[1:] + "."
}

// spaced appends a trailing space when sentence is non-empty.
func spaced(sentence string) string {
	if sentence == "" {
		return ""
	}
	return sentence + " "
}

// words returns the user-facing plural phrase for the enabled variant options.
func words(v Variant) string {
	switch {
	case v.FIPS && v.DualStack:
		return "FIPS and dual-stack endpoints"
	case v.FIPS:
		return "FIPS endpoints"
	}
	return "dual-stack endpoints"
}

// regionName matches valid AWS region identifiers (lowercase letters, digits, and hyphens).
var regionName = lazyRegexp(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// Resolve returns the endpoint URL for service in region, preferring custom configured URLs over published AWS hosts.
// Returns an error for invalid region names, malformed custom URLs, or unpublished endpoint variants.
func Resolve(service Service, region string, asked Choice, configured, from string) (Endpoint, error) {
	region = strings.TrimSpace(region)
	if region != "" && !regionName().MatchString(region) {
		return Endpoint{}, fmt.Errorf("%q is not an AWS region such as us-east-1. Fix the region in provider or "+
			"AWS settings.", region)
	}
	if configured = strings.TrimRight(strings.TrimSpace(configured), "/"); configured != "" {
		parsed, err := url.Parse(configured)
		if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
			return Endpoint{}, fmt.Errorf("%s is %s, which is not a valid HTTP/HTTPS URL. Fix it, or remove it "+
				"to use the published AWS endpoint.", from, configured)
		}
		return Endpoint{Service: service, Region: region, URL: configured, Configured: from}, nil
	}
	if region == "" {
		return Endpoint{}, errors.New("No AWS region is set for " + service.Title + ". Choose a region in provider settings, or set AWS_REGION.")
	}
	if !service.Publishes(region, asked.Variant) {
		return Endpoint{}, &EndpointError{Service: service, Region: region, Asked: asked}
	}
	return Endpoint{Service: service, Region: region, URL: "https://" + service.host(region, asked.Variant), Variant: asked.Variant}, nil
}

// Flag parses an AWS boolean setting ("true" or "false", case-insensitive), returning an error naming where otherwise.
func Flag(where, value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s is %q, which is neither true nor false. Set it to true or false.", where, value)
}

// identityFIPS lists US and Canada regions where STS and IAM Identity Center publish FIPS endpoints.
var identityFIPS = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1"}

// identityRegions lists regions where STS and IAM Identity Center publish dual-stack endpoints.
var identityRegions = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "af-south-1", "ap-east-1", "ap-east-2", "ap-south-1",
	"ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7",
	"ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2", "eu-north-1",
	"eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3", "il-central-1", "me-central-1", "me-south-1", "mx-central-1",
	"sa-east-1", "us-gov-east-1", "us-gov-west-1", "cn-north-1", "cn-northwest-1"}

// STS describes AWS Security Token Service endpoints (GovCloud FIPS reuses the standard host).
var STS = sync.OnceValue(func() Service {
	return Service{ID: "sts", Title: "AWS STS", Prefix: "sts", FIPSPrefix: "sts-fips", FIPS: identityFIPS, DualStack: identityRegions,
		Both: identityFIPS, Hosts: map[string]map[Variant]string{"us-gov-east-1": {{FIPS: true}: "sts.us-gov-east-1.amazonaws.com"},
			"us-gov-west-1": {{FIPS: true}: "sts.us-gov-west-1.amazonaws.com"}}}
})

// SSO describes the IAM Identity Center portal service (FIPS endpoints are dual-stack only).
var SSO = Service{ID: "sso", Title: "IAM Identity Center portal", Prefix: "portal.sso", FIPSPrefix: "portal.sso-fips",
	DualStack: identityRegions, Both: identityFIPS}

// SSOOIDC describes IAM Identity Center OIDC endpoints (FIPS endpoints are dual-stack only).
var SSOOIDC = Service{ID: "sso_oidc", Title: "IAM Identity Center OIDC", Prefix: "oidc", FIPSPrefix: "oidc-fips", DualStack: identityRegions,
	Both: identityFIPS}
