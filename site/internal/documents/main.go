// Command documents writes what icebath.app publishes for the program into dist/site of the checkout it runs in (ICEBATH_SITE_OUT names
// another folder), each document from the package that reads it and checked by that package: the catalogs of models, local models and
// extensions and the archive of the official optional skills under api, the skills index rebuilt from the registries it covers (GitHub read with
// GITHUB_TOKEN when it is set), the client metadata document of the sign-ins to MCP servers under oauth, and the keys releases are signed
// with under keys
package main

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/models"
	localcatalog "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/catalog"
	optional "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/optional/skills"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// Folder of the checkout the documents are written into unless ICEBATH_SITE_OUT names another, the folder the site's worker serves
const defaultOut = "dist/site"

// Address the site answers at, under which every document the program asks for is written
const site = "icebath.app"

// Largest file the host of the site serves, which the skills index stays below as gzip
const assetMax = 25 << 20

// Longest the whole of it may take, the rebuild of the skills index nearly all of it
const budget = 45 * time.Minute

func main() {
	// What the packages log as they work, warnings and worse, as lines of the build's output
	log.Logger = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, NoColor: true}).With().Timestamp().Logger()
	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	err := write(ctx, cmp.Or(os.Getenv("ICEBATH_SITE_OUT"), defaultOut))
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Writes every document into the folder, the first problem ending it with nothing more written
func write(ctx context.Context, out string) error {
	for _, step := range []func(context.Context, string) error{catalogs, skillsIndex, metadata, releaseKeys} {
		if err := step(ctx, out); err != nil {
			return err
		}
	}
	return nil
}

// The catalogs of models, local models and extensions and the archive of the official optional skills, as icebath ships them
func catalogs(_ context.Context, out string) error {
	model := models.Shipped()
	if err := models.CheckCatalog(model); err != nil {
		return fmt.Errorf("The catalog of models, internal/models/model-catalog.json, can't be published. %w", err)
	}
	extension := extensions.ShippedCatalog()
	if err := extensions.CheckCatalog(extension); err != nil {
		return fmt.Errorf("The catalog of extensions, internal/extensions/extension-catalog.json, can't be published. %w", err)
	}
	local := localcatalog.Shipped()
	if err := localcatalog.Check(local); err != nil {
		return fmt.Errorf("The catalog of local models, internal/plugins/defaults/modelproviders/llamacpp/catalog/local-runtime-catalog.json, "+
			"can't be published. %w", err)
	}
	packed := optional.Packed()
	if n, err := skillsIn(packed); err != nil {
		return fmt.Errorf("The archive of the optional skills does not read, so it can't be published: %w", err)
	} else if n == 0 {
		return errors.New("The archive of the optional skills holds no skill, so it can't be published.")
	}
	for _, document := range []struct {
		name string
		data []byte
	}{{"api/model-catalog.json", model}, {"api/extension-catalog.json", extension}, {"api/local-runtime-catalog.json", local},
		{"api/optional-skills.tar.zst", packed}} {
		if err := put(out, document.name, document.data); err != nil {
			return err
		}
	}
	return nil
}

// How many skills an archive of skills holds, each a folder with a SKILL.md, as the hub reads it
func skillsIn(packed []byte) (int, error) {
	n := 0
	err := fs.WalkDir(skills.Archive(packed), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path.Base(p) == "SKILL.md" {
			n++
		}
		return err
	})
	return n, err
}

// The skills index rebuilt from the registries it covers, as gzip, saying what came of each registry
func skillsIndex(ctx context.Context, out string) error {
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	data, listed, err := hub.Rebuild(ctx, client, os.Getenv("GITHUB_TOKEN"))
	if err != nil {
		return err
	}
	for _, found := range listed {
		switch {
		case found.Whole:
			fmt.Printf("%s: %d skills, as it lists them now\n", found.Title, found.Skills)
		case found.Kept == 0:
			warn("%s did not answer whole, and no index before held more of it, so the index holds the %d skills it listed",
				found.Title, found.Skills)
		case found.Kept == found.Skills:
			warn("%s did not answer, so its %d skills are as %s had them", found.Title, found.Skills, found.From)
		default:
			warn("%s did not answer whole, so %d of its %d skills are as %s had them", found.Title, found.Kept, found.Skills, found.From)
		}
	}
	var packed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&packed, gzip.BestCompression)
	if err != nil {
		return err
	}
	if _, err := writer.Write(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if packed.Len() > assetMax {
		return fmt.Errorf("The skills index is %d bytes as gzip, more than the %d the site's host serves in one file.", packed.Len(), assetMax)
	}
	return put(out, "api/skills-index.json.gz", packed.Bytes())
}

// The client ID metadata document of the sign-ins to MCP servers, at the place of the site its own client_id names
func metadata(_ context.Context, out string) error {
	data := mcp.ClientMetadata()
	var document struct {
		ClientID  string   `json:"client_id"`
		Redirects []string `json:"redirect_uris"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("The client metadata document of MCP sign-ins does not read: %w", err)
	}
	address, err := url.Parse(document.ClientID)
	if err != nil || address.Scheme != "https" || address.Host != site || !strings.HasSuffix(address.Path, ".json") ||
		len(document.Redirects) == 0 {
		return fmt.Errorf("The client metadata document of MCP sign-ins names %q as itself, which is no address of %s, or no "+
			"callback, so it can't be published.", document.ClientID, site)
	}
	return put(out, strings.TrimPrefix(address.Path, "/"), data)
}

// The public keys this build trusts to have signed a release, each under the day it was added, and the newest in use as release.pub;
// none while no key is trusted, which the site's build reads from release.pub being absent
func releaseKeys(_ context.Context, out string) error {
	trusted, err := install.Trusted()
	if err != nil {
		return err
	}
	if len(trusted) == 0 {
		fmt.Println("No key is trusted in internal/install/keys.go, so no release key is published")
		return nil
	}
	days := map[string]int{}
	var newest []byte
	for _, key := range trusted {
		day := key.Added.Format(time.DateOnly)
		days[day]++
		name := "keys/release-" + day + ".pub"
		if days[day] > 1 {
			name = fmt.Sprintf("keys/release-%s-%d.pub", day, days[day])
		}
		text := []byte(strings.TrimSpace(key.PEM) + "\n")
		if err := put(out, name, text); err != nil {
			return err
		}
		if key.Retired.IsZero() {
			newest = text
		}
	}
	if newest == nil {
		return errors.New("Every key of internal/install/keys.go is retired, so no key signs the releases now.")
	}
	return put(out, "keys/release.pub", newest)
}

// Writes one document below the folder, its folders made, and says so
func put(out, name string, data []byte) error {
	file := filepath.Join(out, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file, data, 0o644); err != nil {
		return err
	}
	fmt.Printf("Wrote %s, %d bytes\n", name, len(data))
	return nil
}

// Says a problem the build goes on despite, as a warning of the workflow when it runs in GitHub Actions
func warn(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		line = "::warning title=Skills index::" + line
	}
	fmt.Println(line)
}
