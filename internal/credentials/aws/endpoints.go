package aws

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// One partition of AWS: the regions it holds and the domains of its ordinary and dual-stack hosts, as AWS's partition data writes them
type Partition struct {
	Name            string
	DNSSuffix       string
	DualStackSuffix string
	regions         *regexp.Regexp
}

// Partitions of AWS, the aws partition last as the one a region no other matches is in, as AWS's own partition lookup falls back to it
var partitions = []Partition{
	{Name: "aws-cn", DNSSuffix: "amazonaws.com.cn", DualStackSuffix: "api.amazonwebservices.com.cn", regions: regexp.MustCompile(`^cn-\w+-\d+$`)},
	{Name: "aws-us-gov", DNSSuffix: "amazonaws.com", DualStackSuffix: "api.aws", regions: regexp.MustCompile(`^us-gov-\w+-\d+$`)},
	{Name: "aws-iso", DNSSuffix: "c2s.ic.gov", DualStackSuffix: "api.aws.ic.gov", regions: regexp.MustCompile(`^us-iso-\w+-\d+$`)},
	{Name: "aws-iso-b", DNSSuffix: "sc2s.sgov.gov", DualStackSuffix: "api.aws.scloud", regions: regexp.MustCompile(`^us-isob-\w+-\d+$`)},
	{Name: "aws-iso-e", DNSSuffix: "cloud.adc-e.uk", DualStackSuffix: "api.cloud-aws.adc-e.uk", regions: regexp.MustCompile(`^eu-isoe-\w+-\d+$`)},
	{Name: "aws-iso-f", DNSSuffix: "csp.hci.ic.gov", DualStackSuffix: "api.aws.hci.ic.gov", regions: regexp.MustCompile(`^us-isof-\w+-\d+$`)},
	{Name: "aws-eusc", DNSSuffix: "amazonaws.eu", DualStackSuffix: "api.amazonwebservices.eu", regions: regexp.MustCompile(`^eusc-(de)-\w+-\d+$`)},
	{Name: "aws", DNSSuffix: "amazonaws.com", DualStackSuffix: "api.aws", regions: regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`)},
}

// Partition of the region, the aws partition for one that no other partition's regions match
func PartitionOf(region string) Partition {
	for _, p := range partitions {
		if p.regions.MatchString(region) {
			return p
		}
	}
	return partitions[len(partitions)-1]
}

// DNS suffix of the ordinary hosts of the partition the region is in
func Suffix(region string) string {
	return PartitionOf(region).DNSSuffix
}

// Whether the host is one of AWS's, under the ordinary or the dual-stack domain of one of its partitions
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

// Kind of host asked of AWS: FIPS, whose TLS library is validated against FIPS 140, and dual-stack, which answers over IPv4 and IPv6;
// neither is the ordinary host
type Variant struct {
	FIPS, DualStack bool
}

// The variant as a sentence names it, such as a FIPS host that is dual-stack
func (v Variant) String() string {
	switch {
	case v.FIPS && v.DualStack:
		return "FIPS host that is dual-stack"
	case v.FIPS:
		return "FIPS host"
	case v.DualStack:
		return "dual-stack host"
	}
	return "ordinary host"
}

// What is asked of AWS's hosts, and where each ask was read: a variable, the key of an AWS profile, or the switch of the caller's own
// setting. Empty where nothing asked
type Choice struct {
	Variant
	FIPSFrom, DualStackFrom string
}

// A service of AWS icebath calls, with the hosts AWS publishes for it
type Service struct {
	// Identifier of its configured endpoints, after AWS_ENDPOINT_URL_ in upper case and as the key under a services section of the AWS
	// config, such as bedrock_runtime. Empty for a service whose address nothing configures
	ID string
	// Name a user reads, such as Bedrock Runtime
	Title string
	// First labels of its ordinary hosts and of its FIPS hosts, such as bedrock-runtime and bedrock-runtime-fips
	Prefix, FIPSPrefix string
	// Its ordinary hosts are on the dual-stack domain of their partition, as Bedrock Mantle's are, so asking for dual-stack changes nothing
	Stacked bool
	// Regions AWS publishes a host of each variant in: FIPS, dual-stack, and FIPS that is dual-stack. A region of none has none
	FIPS, DualStack, Both []string
	// Hosts of a variant in a region that differ from the pattern, such as STS's FIPS host in GovCloud, which is its ordinary one
	Hosts map[string]map[Variant]string
}

// Variable that configures the address of the service, such as AWS_ENDPOINT_URL_BEDROCK_RUNTIME. Empty for a service of none
func (s Service) Variable() string {
	if s.ID == "" {
		return ""
	}
	return "AWS_ENDPOINT_URL_" + strings.ToUpper(s.ID)
}

// Whether AWS publishes a host of the variant of the service in the region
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

// Host of the variant of the service in the region, built as AWS builds it whether or not it publishes one there. Empty for a region that
// is not an AWS region name, so a region setting such as x.example.test/ never becomes part of a host a request goes to
func (s Service) host(region string, v Variant) string {
	if !regionName.MatchString(region) {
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

// Region and variant of an address that is a host AWS publishes of the service, a host of a region that differs from the pattern read
// first, so GovCloud's STS host, its ordinary and its FIPS one, reads as FIPS. false for any other address, one a user configured among
// them
func (s Service) Owns(address string) (string, Variant, bool) {
	host := strings.ToLower(hostOf(address))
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

// Host of an address, written with or without its scheme, without its port
func hostOf(address string) string {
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

// Address a service of AWS is called at
type Endpoint struct {
	Service Service
	// Region the address serves, which requests to it are signed for
	Region string
	// Scheme and host, and the path a configured address has, without a trailing slash
	URL string
	// Kind of host AWS publishes it as, zero for a configured address
	Variant Variant
	// Where a configured address came from, such as AWS_ENDPOINT_URL_BEDROCK_RUNTIME. Empty for a host AWS publishes
	Configured string
}

// Host of the address
func (e Endpoint) Host() string {
	return hostOf(e.URL)
}

// A host asked of a service in a region where AWS publishes none of that kind
type EndpointError struct {
	Service Service
	Region  string
	Asked   Choice
}

func (e *EndpointError) Error() string {
	s, asked := e.Service, e.Asked
	if asked.FIPS && !asked.DualStack && s.Publishes(e.Region, Variant{FIPS: true, DualStack: true}) {
		return fmt.Sprintf("AWS publishes the FIPS host of %s in %s only as a dual-stack host, which answers over IPv4 and IPv6. %sTurn "+
			"dual-stack hosts on as well%s.", s.Title, e.Region, spaced(askedBy(asked, asked.Variant)), e.ways())
	}
	if asked.FIPS && asked.DualStack && s.Publishes(e.Region, Variant{FIPS: true}) {
		return fmt.Sprintf("AWS does not publish a dual-stack FIPS host for %s in %s. %sTurn dual-stack hosts off so icebath uses "+
			"the FIPS host %s%s.", s.Title, e.Region, spaced(askedBy(asked, Variant{DualStack: true})), s.host(e.Region, Variant{FIPS: true}),
			e.ways())
	}
	// The kind that is missing: FIPS where the region has no FIPS host at all, otherwise what was asked
	v := asked.Variant
	if v.FIPS && !s.Publishes(e.Region, Variant{FIPS: true}) {
		v.DualStack = false
	}
	text := fmt.Sprintf("AWS does not publish any %s for %s in %s, and icebath does not fall back to another host.", v, s.Title, e.Region)
	ways := []string{"turn " + words(v) + " off"}
	if regions := s.publishing(v); len(regions) > 0 {
		text += " The regions with one are " + strings.Join(regions, ", ") + "."
		ways = append([]string{"pick one of them"}, ways...)
	}
	if variable := s.Variable(); variable != "" {
		ways = append(ways, "set "+variable+" to the address to use")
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

// Regions the service publishes a host of the variant in, in the order its data lists them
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

// The way out of a refusal beside the switches: the variable that sends the service to an address of the user's choosing
func (e *EndpointError) ways() string {
	if variable := e.Service.Variable(); variable != "" {
		return ", or set " + variable + " to the address to use"
	}
	return ""
}

// Where each part of the variant was asked, as a sentence. Empty when the asks name nowhere
func askedBy(asked Choice, v Variant) string {
	var from []string
	if v.FIPS && asked.FIPSFrom != "" {
		from = append(from, "FIPS is asked by "+asked.FIPSFrom)
	}
	if v.DualStack && asked.DualStackFrom != "" {
		from = append(from, "dual-stack is asked by "+asked.DualStackFrom)
	}
	if len(from) == 0 {
		return ""
	}
	text := strings.Join(from, ", and ")
	return strings.ToUpper(text[:1]) + text[1:] + "."
}

// A sentence followed by the space before the next one, nothing for none
func spaced(sentence string) string {
	if sentence == "" {
		return ""
	}
	return sentence + " "
}

// The switches of the variant as a user turns them, such as FIPS hosts
func words(v Variant) string {
	switch {
	case v.FIPS && v.DualStack:
		return "FIPS and dual-stack hosts"
	case v.FIPS:
		return "FIPS hosts"
	}
	return "dual-stack hosts"
}

// regionName matches an AWS region name: lower case letters, digits and hyphens, with a letter or digit at each end.
var regionName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// Address of the service in the region: the configured address when one is given, since AWS's configured endpoints win over FIPS and
// dual-stack, otherwise the host AWS publishes of the variant asked; an *EndpointError where it publishes none, never another host. A
// region that is not an AWS region name is refused before either, since requests to a configured address are signed for the region and
// its callers build the hosts of other Bedrock services from it
func Resolve(service Service, region string, asked Choice, configured, from string) (Endpoint, error) {
	region = strings.TrimSpace(region)
	if region != "" && !regionName.MatchString(region) {
		return Endpoint{}, fmt.Errorf("%q is not an AWS region such as us-east-1. Correct the region in the provider's settings or in "+
			"your AWS settings.", region)
	}
	if configured = strings.TrimRight(strings.TrimSpace(configured), "/"); configured != "" {
		parsed, err := url.Parse(configured)
		if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
			return Endpoint{}, fmt.Errorf("%s is %s, which is not a URL with a scheme and a host, such as https://host. Correct it, or remove it "+
				"so icebath uses the host AWS publishes.", from, configured)
		}
		return Endpoint{Service: service, Region: region, URL: configured, Configured: from}, nil
	}
	if region == "" {
		return Endpoint{}, errors.New("No AWS region is set for " + service.Title + ". Pick a region in the provider's settings, or set AWS_REGION.")
	}
	if !service.Publishes(region, asked.Variant) {
		return Endpoint{}, &EndpointError{Service: service, Region: region, Asked: asked}
	}
	return Endpoint{Service: service, Region: region, URL: "https://" + service.host(region, asked.Variant), Variant: asked.Variant}, nil
}

// Switch a variable or a key of an AWS profile sets: true or false in any case, as AWS reads them. An error naming where it was read for
// any other value, which is never taken as off
func Flag(where, value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s is %q, which AWS reads as neither true nor false. Set it to true or false.", where, value)
}

// Regions where the US and Canada hosts of AWS's identity services have FIPS hosts, as STS and IAM Identity Center publish them
var identityFIPS = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1"}

// Regions where STS and IAM Identity Center publish dual-stack hosts, China's among them
var identityRegions = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "af-south-1", "ap-east-1", "ap-east-2", "ap-south-1",
	"ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7",
	"ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2", "eu-north-1",
	"eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3", "il-central-1", "me-central-1", "me-south-1", "mx-central-1",
	"sa-east-1", "us-gov-east-1", "us-gov-west-1", "cn-north-1", "cn-northwest-1"}

// AWS STS, which signs in with roles and web identities and says whose keys sign. Its FIPS host in GovCloud is its ordinary one
var STS = Service{ID: "sts", Title: "AWS STS", Prefix: "sts", FIPSPrefix: "sts-fips", FIPS: identityFIPS, DualStack: identityRegions,
	Both: identityFIPS, Hosts: map[string]map[Variant]string{"us-gov-east-1": {{FIPS: true}: "sts.us-gov-east-1.amazonaws.com"},
		"us-gov-west-1": {{FIPS: true}: "sts.us-gov-west-1.amazonaws.com"}}}

// The portal of IAM Identity Center, which gives the keys of an AWS SSO sign-in. Its FIPS hosts are dual-stack only
var SSO = Service{ID: "sso", Title: "the IAM Identity Center portal", Prefix: "portal.sso", FIPSPrefix: "portal.sso-fips",
	DualStack: identityRegions, Both: identityFIPS}

// IAM Identity Center's OIDC service, which renews an AWS SSO sign-in. Its FIPS hosts are dual-stack only
var SSOOIDC = Service{ID: "sso_oidc", Title: "IAM Identity Center OIDC", Prefix: "oidc", FIPSPrefix: "oidc-fips", DualStack: identityRegions,
	Both: identityFIPS}
