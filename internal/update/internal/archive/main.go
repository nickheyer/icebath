// Command archive updates the channel archive with a release build so the self-updater can read it.
// The release workflow runs it on main after publishing vX.Y.Z-<channel>.<sequence>, signs each printed file, and commits them.
// Env vars: RELEASE_TAG, RELEASE_COMMIT, RELEASE_REPOSITORY (owner/name, default lotekrelay/icebath), and RELEASE_ARCHIVE (default releases).
package main

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Archive directory in the checkout served from main via raw.githubusercontent.com (matching updates.archive).
const defaultArchive = "releases"

func main() {
	if err := publish(); err != nil {
		fmt.Fprintln(os.Stderr, failed(err))
		os.Exit(1)
	}
}

// failed formats an error as a single sanitized line for workflow logs, stripping escape sequences, control characters, and Unicode TAG characters.
func failed(err error) string {
	return "archive: " + strs.Line(safetext.StripTags(safetext.SanitizeDisplay(err.Error())))
}

// publish writes the tag build into the archive and prints each written file path on its own line.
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
