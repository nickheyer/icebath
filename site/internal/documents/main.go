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

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	optional "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/optional/skills"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
)

// defaultOut is the output directory served by the worker unless ICEBATH_SITE_OUT overrides it.
const defaultOut = "dist/site"

// site is the canonical host for published metadata URLs.
const site = "icebath.app"

// assetMax is the 25 MiB per-file asset limit for Cloudflare Workers.
const assetMax = 25 << 20

// budget caps the total runtime, mostly spent rebuilding the skills index.
const budget = 45 * time.Minute

func main() {
	// Log package warnings and errors to stderr.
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

// write generates all site documents in out, stopping on the first error.
func write(ctx context.Context, out string) error {
	for _, step := range []func(context.Context, string) error{catalogs, skillsIndex, metadata, releaseKeys} {
		if err := step(ctx, out); err != nil {
			return err
		}
	}
	return nil
}

// catalogs publishes the extension catalog and the official optional skills archive that icebath ships.
func catalogs(_ context.Context, out string) error {
	extension := extensions.ShippedCatalog()
	if err := extensions.CheckCatalog(extension); err != nil {
		return fmt.Errorf("invalid extension catalog (internal/extensions/extension-catalog.json): %w", err)
	}
	packed := optional.Packed()
	if n, err := skillsIn(packed); err != nil {
		return fmt.Errorf("read optional skills archive: %w", err)
	} else if n == 0 {
		return errors.New("optional skills archive is empty")
	}
	for _, document := range []struct {
		name string
		data []byte
	}{{"api/extension-catalog.json", extension}, {"api/optional-skills.tar.zst", packed}} {
		if err := put(out, document.name, document.data); err != nil {
			return err
		}
	}
	return nil
}

// skillsIn counts skills (directories containing SKILL.md) in a packed archive.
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

// skillsIndex rebuilds the registry skills index and writes it as gzip.
func skillsIndex(ctx context.Context, out string) error {
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	data, listed, err := hub.Rebuild(ctx, client, os.Getenv("GITHUB_TOKEN"))
	if err != nil {
		return err
	}
	for _, found := range listed {
		switch {
		case found.Whole:
			fmt.Printf("%s: %d skills listed\n", found.Title, found.Skills)
		case found.Kept == 0:
			warn("%s returned a partial response and has no cached fallback (using %d listed skills)",
				found.Title, found.Skills)
		case found.Kept == found.Skills:
			warn("%s did not respond (keeping %d cached skills from %s)", found.Title, found.Skills, found.From)
		default:
			warn("%s returned a partial response (keeping %d of %d cached skills from %s)", found.Title, found.Kept, found.Skills, found.From)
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
		return fmt.Errorf("compressed skills index is %d bytes, exceeding the %d-byte asset limit", packed.Len(), assetMax)
	}
	return put(out, "api/skills-index.json.gz", packed.Bytes())
}

// metadata writes the MCP OAuth client metadata document to the path specified by its client_id.
func metadata(_ context.Context, out string) error {
	data := mcp.ClientMetadata()
	var document struct {
		ClientID  string   `json:"client_id"`
		Redirects []string `json:"redirect_uris"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse MCP client metadata: %w", err)
	}
	address, err := url.Parse(document.ClientID)
	if err != nil || address.Scheme != "https" || address.Host != site || !strings.HasSuffix(address.Path, ".json") ||
		len(document.Redirects) == 0 {
		return fmt.Errorf("invalid MCP client metadata: client_id %q must be an https://%s/*.json URL with at least one redirect_uri",
			document.ClientID, site)
	}
	return put(out, strings.TrimPrefix(address.Path, "/"), data)
}

// releaseKeys writes trusted release public keys by date and publishes the active key as keys/release.pub.
func releaseKeys(_ context.Context, out string) error {
	trusted, err := install.Trusted()
	if err != nil {
		return err
	}
	if len(trusted) == 0 {
		fmt.Println("No trusted keys in internal/install/keys.go, skipping release key export")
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
		return errors.New("all release keys in internal/install/keys.go are retired")
	}
	return put(out, "keys/release.pub", newest)
}

// put writes data to name under out, creating parent directories as needed.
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

// warn prints a non-fatal build warning, formatted for GitHub Actions when running in CI.
func warn(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		line = "::warning title=Skills index::" + line
	}
	fmt.Println(line)
}
