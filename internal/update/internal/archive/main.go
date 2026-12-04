// Command archive writes into the channel archive of the repository the build a release published to a channel, as the self-update reads
// the archive: the release workflow runs it in the checkout of main once the release of a tag vX.Y.Z-<channel>.<sequence> is out, then signs
// each file it names on its output and commits them. RELEASE_TAG names the tag, RELEASE_COMMIT the commit the tag names, RELEASE_REPOSITORY
// the repository as owner/name (nickheyer/icebath by default) and RELEASE_ARCHIVE the folder of the archive (releases by default)
package main

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/update"
)

// Folder of the archive in the checkout, which raw.githubusercontent.com serves from main as updates.archive names it
const defaultArchive = "releases"

func main() {
	if err := publish(); err != nil {
		fmt.Fprintln(os.Stderr, "archive: "+err.Error())
		os.Exit(1)
	}
}

// Writes the build of the tag into the archive and prints the path of each file written, one a line
func publish() error {
	tag := strings.TrimSpace(os.Getenv("RELEASE_TAG"))
	channel, sequence, ok := update.PublishedTo(tag)
	if !ok {
		return fmt.Errorf("RELEASE_TAG %q does not match an archive channel. An archive tag is vX.Y.Z-<channel>.<sequence>, with a channel "+
			"other than stable or main.", tag)
	}
	repository := cmp.Or(strings.TrimSpace(os.Getenv("RELEASE_REPOSITORY")), strings.TrimPrefix(install.Repository, "https://github.com/"))
	dir := cmp.Or(strings.TrimSpace(os.Getenv("RELEASE_ARCHIVE")), defaultArchive)
	written, err := update.Publish(dir, update.Published{Channel: channel, Sequence: sequence, Tag: tag,
		Commit: strings.TrimSpace(os.Getenv("RELEASE_COMMIT")), Repository: repository})
	if err != nil {
		return err
	}
	for _, key := range written {
		fmt.Println(path.Join(dir, key))
	}
	return nil
}
