package preview

import (
	"net/url"
	"strconv"
	"strings"
)

// PullLink reads a pull request reference from a pasted GitHub link (https://github.com/owner/repo/pull/12, with or without a trailing
// part such as /files) or the short form owner/repo#12. It reports false for anything else.
func PullLink(link string) (owner, repo string, number int64, ok bool) {
	link = strings.TrimSpace(link)
	if short, n, cut := strings.Cut(link, "#"); cut && !strings.Contains(short, "://") {
		owner, repo, split := strings.Cut(short, "/")
		number, err := strconv.ParseInt(n, 10, 64)
		if !split || strings.Contains(repo, "/") || err != nil {
			return "", "", 0, false
		}
		return owner, repo, number, true
	}
	parts, ok := linkParts(link, "github.com", "www.github.com")
	if !ok || len(parts) < 4 || parts[2] != "pull" {
		return "", "", 0, false
	}
	number, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return "", "", 0, false
	}
	return parts[0], parts[1], number, true
}

// IssueLink reads an issue reference from a pasted Linear link (https://linear.app/acme/issue/ENG-12/title) or the short form
// acme/ENG-12. It reports false for anything else.
func IssueLink(link string) (workspace, identifier string, ok bool) {
	link = strings.TrimSpace(link)
	if !strings.Contains(link, "://") && !strings.HasPrefix(strings.ToLower(link), "linear.app/") {
		workspace, identifier, split := strings.Cut(link, "/")
		if !split || strings.Contains(identifier, "/") {
			return "", "", false
		}
		return workspace, identifier, true
	}
	parts, ok := linkParts(link, "linear.app", "www.linear.app")
	if !ok || len(parts) < 3 || parts[1] != "issue" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// linkParts returns the non-empty path segments of an https link on one of hosts, adding the scheme a pasted link may lack.
func linkParts(link string, hosts ...string) ([]string, bool) {
	if !strings.Contains(link, "://") {
		link = "https://" + link
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, false
	}
	host := strings.ToLower(parsed.Hostname())
	known := false
	for _, want := range hosts {
		known = known || host == want
	}
	if !known {
		return nil, false
	}
	var parts []string
	for _, part := range strings.Split(parsed.Path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts, true
}
