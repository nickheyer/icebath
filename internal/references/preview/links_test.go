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

// TestCheckPullAndCheckIssueReadTheShapes verifies that CheckPull and CheckIssue accept valid references, trimmed and with the issue
// identifier upper-cased, and refuse malformed ones.
func TestCheckPullAndCheckIssueReadTheShapes(t *testing.T) {
	if owner, repo, err := CheckPull(" owner-1 ", " repo.go ", 12); err != nil || owner != "owner-1" || repo != "repo.go" {
		t.Errorf("CheckPull(owner-1, repo.go, 12) = %q, %q, %v, want owner-1 and repo.go", owner, repo, err)
	}
	for _, c := range []struct{ owner, repo string }{{"-owner", "repo"}, {"owner--1", "repo"}, {"owner", ".."}, {"owner", "re po"}} {
		if _, _, err := CheckPull(c.owner, c.repo, 1); err == nil {
			t.Errorf("CheckPull(%q, %q, 1) succeeded, want an error", c.owner, c.repo)
		}
	}
	if workspace, identifier, err := CheckIssue(" acme ", "eng-12"); err != nil || workspace != "acme" || identifier != "ENG-12" {
		t.Errorf("CheckIssue(acme, eng-12) = %q, %q, %v, want acme and ENG-12", workspace, identifier, err)
	}
	for _, c := range []struct{ workspace, identifier string }{{"_acme", "ENG-1"}, {"acme", "ENG-0"}, {"acme", "12-ENG"}} {
		if _, _, err := CheckIssue(c.workspace, c.identifier); err == nil {
			t.Errorf("CheckIssue(%q, %q) succeeded, want an error", c.workspace, c.identifier)
		}
	}
	for value, want := range map[string]string{" #a1B2c3 ": "#a1B2c3", "#abc": "#abc", "#abcd": "", "red": ""} {
		if got := color(value); got != want {
			t.Errorf("color(%q) = %q, want %q", value, got, want)
		}
	}
}

// TestExcerptStripsMarkup verifies that Excerpt drops headings, images, link targets, tags, and emphasis, and collapses whitespace.
func TestExcerptStripsMarkup(t *testing.T) {
	body := "# Title\n\nSee ![shot](https://img.example.com/y.png) the [docs](https://example.com) for <b>**bold**</b> `code` __u__."
	if got, want := Excerpt(body), "See the docs for bold code u."; got != want {
		t.Errorf("Excerpt(%q) = %q, want %q", body, got, want)
	}
	if got := Excerpt(" \n "); got != "" {
		t.Errorf("Excerpt of blank text = %q, want empty", got)
	}
}
