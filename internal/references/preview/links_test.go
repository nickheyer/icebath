package preview

import (
	"strconv"
	"testing"
)

// TestPullLinkReadsLinksWithoutAScheme verifies that a GitHub pull request link pasted without its scheme, with a fragment or a trailing
// part, reads like the full link, and that the short form still reads.
func TestPullLinkReadsLinksWithoutAScheme(t *testing.T) {
	for link, want := range map[string]string{
		"github.com/owner/repo/pull/12#issuecomment-1": "owner/repo#12",
		"www.github.com/owner/repo/pull/12/files":      "owner/repo#12",
		"https://github.com/owner/repo/pull/12":        "owner/repo#12",
		"owner/repo#12":                                "owner/repo#12",
		"github.com/owner/repo/issues/12":              "",
		"gitlab.com/owner/repo/pull/12":                "",
	} {
		owner, repo, number, ok := PullLink(link)
		got := ""
		if ok {
			got = owner + "/" + repo + "#" + strconv.FormatInt(number, 10)
		}
		if got != want {
			t.Errorf("PullLink(%q) = %q, want %q", link, got, want)
		}
	}
}

// TestIssueLinkReadsLinksWithoutAScheme verifies that a Linear issue link pasted without its scheme, on either host, reads like the
// full link.
func TestIssueLinkReadsLinksWithoutAScheme(t *testing.T) {
	for link, want := range map[string]string{
		"www.linear.app/acme/issue/ENG-12":          "acme/ENG-12",
		"linear.app/acme/issue/ENG-12/a-title":      "acme/ENG-12",
		"https://linear.app/acme/issue/ENG-12":      "acme/ENG-12",
		"acme/ENG-12":                               "acme/ENG-12",
		"www.linear.app/acme/project/roadmap-12345": "",
	} {
		workspace, identifier, ok := IssueLink(link)
		got := ""
		if ok {
			got = workspace + "/" + identifier
		}
		if got != want {
			t.Errorf("IssueLink(%q) = %q, want %q", link, got, want)
		}
	}
}
