package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// localTrees lists icebath's host-local trees in a profile folder, excluded from exports, archives and distributions with the credential
// stores (config.Secrets): the npm token file, webhook state, browser sign-in profiles, the desktop and debugging browsers' data, the
// egress proxy, the commands' home folder, backups and state snapshots.
var localTrees = []string{"npmrc", "webhooks", "browser_auth", "bot-desktop", "browser-profiles", "browser_profiles", "proxy", "chrome-debug",
	"home", "backups", "state-snapshots"}

// stores holds what a profile keeps back from exports, copies and distributions: its credential stores and host-local trees as
// slash-separated paths relative to the profile folder, and the credential locations that mark an entry wherever it sits.
type stores struct {
	paths   []string
	secrets config.Secrets
}

// storesOf returns icebath's host-local trees and every credential store core and the plugins know.
func storesOf(cfg *config.Config) stores {
	secrets := cfg.Secrets()
	return stores{paths: slices.Concat(localTrees, secrets.Stores()), secrets: secrets}
}

// Backup copies of credential stores at the profile root.
var storeCopy = lazyRegexp(`^(?:auth\.json\..+|\.env\.bak.*|config\.yaml\.(?:bak-\d{8}t\d{6}z(?:\.\d+)?|bak\.\d+|corrupt\..*|bak-pre-migrate-.*))$`)

// Host-local runtime directories excluded from profile exports and copies.
var runtimeTrees = []string{"installs", "tools", "cache"}

// textSuffix reports whether ext, a lowercase file extension, marks a file scanned for secret redaction during export.
func textSuffix(ext string) bool {
	switch ext {
	case ".md", ".txt", ".yaml", ".yml", ".json", ".jsonl", ".toml", ".ini", ".cfg", ".conf", ".py", ".sh", ".bash", ".zsh", ".js", ".ts",
		".tsx", ".jsx", ".css", ".html", ".xml", ".csv":
		return true
	}
	return false
}

func folded(parts []string) []string {
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = strings.ToLower(part)
	}
	return out
}

// private reports whether parts points to or inside a credential store or a root credential backup.
func (s stores) private(parts []string) bool {
	parts = folded(parts)
	if len(parts) == 1 && storeCopy().MatchString(parts[0]) {
		return true
	}
	for _, store := range s.paths {
		storeParts := strings.Split(strings.ToLower(store), "/")
		if len(storeParts) <= len(parts) && slices.Equal(storeParts, parts[:len(storeParts)]) {
			return true
		}
	}
	return false
}

// store reports whether rel (slash-separated) is a credential store, host-local tree or backup excluded from exports, or names a
// credential location or the desktop browser's data wherever it sits.
func (s stores) store(rel string) bool {
	return s.private(parts(rel)) || s.secrets.Marked(rel) || slices.Contains(folded(parts(rel)), "bot-desktop")
}

// holds reports whether a credential store exists below parts.
func (s stores) holds(parts []string) bool {
	parts = folded(parts)
	for _, store := range s.paths {
		storeParts := strings.Split(strings.ToLower(store), "/")
		if len(storeParts) > len(parts) && slices.Equal(parts, storeParts[:len(parts)]) {
			return true
		}
	}
	return false
}

// unexportable reports whether entry should be excluded from profile exports (caches, sockets, temp files, special files).
func unexportable(entry fs.DirEntry) bool {
	name := entry.Name()
	if name == "__pycache__" || strings.HasSuffix(name, ".sock") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".pyc") ||
		strings.HasSuffix(name, ".pyo") {
		return true
	}
	// Windows junctions are distinguished from other irregular entries when read via fsx.LinkText.
	mode := entry.Type()
	return !(mode.IsRegular() || mode.IsDir() || mode&(fs.ModeSymlink|fs.ModeIrregular) != 0)
}

// waiting holds a deferred symlink's target text and destination path until its target exists.
type waiting struct {
	text, at string
}

// placeLinks creates deferred links once regular files and directories are in place.
// Where symlinks are unavailable, fsx.Relink creates a fallback junction or file copy, retrying chained
// links across passes. Broken links that remain dangling are skipped with a warning.
func placeLinks(left []waiting) error {
	for len(left) > 0 {
		var still []waiting
		for _, link := range left {
			err := fsx.Relink(link.text, link.at)
			switch {
			case err == nil:
			case errors.Is(err, fsx.ErrDangling):
				still = append(still, link)
			default:
				return err
			}
		}
		if len(still) == len(left) {
			for _, link := range still {
				log.Warn().Str("link", link.at).Str("target", link.text).Msg("Skipped a broken link because symbolic links cannot be created here " +
					"and no fallback copy can be made")
			}
			return nil
		}
		left = still
	}
	return nil
}

// copyTree copies src to dst preserving links and permissions, omitting entries for which skip returns true. A junction is copied as
// the link it stands for, and where no symbolic link can be made a junction or a copy stands for each link.
func copyTree(src, dst string, skip func(rel string, entry fs.DirEntry) bool) error {
	// The tree is the folder src leads to, so a link or a junction at src itself is followed. One inside the tree is copied as a link
	// and never entered.
	if followed := fsx.Resolved(src); fsx.IsDir(followed) {
		src = followed
	}
	var links []waiting
	err := filepath.WalkDir(src, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, at)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if rel == "." {
			return os.MkdirAll(target, 0o755)
		}
		if skip(filepath.ToSlash(rel), entry) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(at)
			if err != nil {
				return err
			}
			links = append(links, waiting{text: link, at: target})
			return nil
		case entry.Type()&fs.ModeIrregular != 0:
			// Any other special file has no copy.
			if link, ok := fsx.LinkText(src, at, entry.Type()); ok {
				links = append(links, waiting{text: link, at: target})
			}
			return nil
		case entry.IsDir():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		return fsx.Copy(at, target)
	})
	if err != nil {
		return err
	}
	// Create links after files and directories so fallback copies or junctions find their targets in place.
	return placeLinks(links)
}

// parts splits a slash-separated relative path into components.
func parts(rel string) []string {
	return strings.Split(rel, "/")
}

// textFile reports whether name is a text file eligible for secret redaction during export.
func textFile(name string) bool {
	lower := strings.ToLower(name)
	return name == ".cursorrules" || strings.HasSuffix(lower, ".env.example") || strings.HasPrefix(lower, "config.yaml.") || textSuffix(path.Ext(lower))
}

// secretBlocking matches a whole ${NAME} or ${env:NAME} reference, which is kept in exports.
var secretBlocking = lazyRegexp(`^\$\{(?:env:)?[A-Za-z_][A-Za-z0-9_]*\}$`)

// derefNode resolves YAML alias nodes to their target node.
func derefNode(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		return node.Alias
	}
	return node
}

// omitRecursiveAliases replaces each alias that points back into an enclosing anchor with null, leaving shared anchors elsewhere intact.
func omitRecursiveAliases(root *yaml.Node) {
	active := make(map[*yaml.Node]bool)
	var walk func(*yaml.Node)
	walk = func(node *yaml.Node) {
		if node.Kind == yaml.AliasNode && active[node.Alias] {
			*node = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
			return
		}
		if node.Anchor != "" {
			active[node] = true
			defer delete(active, node)
		}
		for _, child := range node.Content {
			walk(child)
		}
	}
	walk(root)
}

// scalarCredential reports whether a YAML scalar at path holds a literal credential value rather than empty, null, or an env reference.
func scalarCredential(secret func([]string) bool, path []string, value *yaml.Node) bool {
	value = derefNode(value)
	if value == nil || value.Kind != yaml.ScalarNode {
		return false
	}
	if value.Value == "" || value.Tag == "!!null" || secretBlocking().MatchString(value.Value) {
		return false
	}
	return secret(path) || redact.File(value.Value, true) != value.Value
}

// takeVisit consumes one YAML node visit from budget and reports whether visits remain.
func takeVisit(budget *int) bool {
	if *budget <= 0 {
		return false
	}
	*budget--
	return true
}

// stripSecrets removes credential keys and secret sequence elements recursively while preserving remaining order and formatting.
// It returns false when alias fan-out exhausts budget.
func stripSecrets(cfg *config.Config, node *yaml.Node, path []string, budget *int) bool {
	omitRecursiveAliases(node)
	return stripNode(cfg.SecretAt(), cfg.DeclaredSecretAt(), node, path, budget, map[*yaml.Node]bool{})
}

// stripNode removes credential scalars and emptied declared-secret groups under node at path.
func stripNode(secret, declaredSecret func([]string) bool, node *yaml.Node, path []string, budget *int,
	emptied map[*yaml.Node]bool) bool {
	if !takeVisit(budget) {
		return false
	}
	node = derefNode(node)
	if node == nil {
		return true
	}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); {
			if !takeVisit(budget) {
				return false
			}
			keyNode, value := node.Content[i], node.Content[i+1]
			if config.Merging(keyNode) {
				dropped, ok := stripMerge(secret, declaredSecret, value, path, budget, emptied)
				if !ok {
					return false
				}
				if dropped && declaredSecret(path) {
					node.Content = slices.Delete(node.Content, i, i+2)
					continue
				}
				i += 2
				continue
			}
			at := append(slices.Clip(path), keyNode.Value)
			target := derefNode(value)
			if scalarCredential(secret, at, target) {
				node.Content = slices.Delete(node.Content, i, i+2)
				continue
			}
			if target != nil && (target.Kind == yaml.MappingNode || target.Kind == yaml.SequenceNode) {
				had := len(target.Content) > 0 || emptied[target]
				if !stripNode(secret, declaredSecret, target, at, budget, emptied) {
					return false
				}
				if had && len(target.Content) == 0 {
					emptied[target] = true
					if declaredSecret(at) {
						node.Content = slices.Delete(node.Content, i, i+2)
						continue
					}
				}
			}
			i += 2
		}
	case yaml.SequenceNode:
		var kept []*yaml.Node
		for idx, item := range node.Content {
			if !takeVisit(budget) {
				return false
			}
			at := append(slices.Clip(path), strconv.Itoa(idx))
			target := derefNode(item)
			if scalarCredential(secret, at, target) {
				continue
			}
			if target != nil && (target.Kind == yaml.MappingNode || target.Kind == yaml.SequenceNode) {
				had := len(target.Content) > 0 || emptied[target]
				if !stripNode(secret, declaredSecret, target, at, budget, emptied) {
					return false
				}
				if had && len(target.Content) == 0 {
					emptied[target] = true
					if declaredSecret(at) {
						continue
					}
				}
			}
			kept = append(kept, item)
		}
		node.Content = kept
	}
	return true
}

// stripMerge strips credentials from the mapping or sequence of mappings targeted by a << merge key at path,
// reporting whether every merged target became empty and whether the visit budget held.
func stripMerge(secret, declaredSecret func([]string) bool, value *yaml.Node, path []string, budget *int,
	emptied map[*yaml.Node]bool) (bool, bool) {
	if !takeVisit(budget) {
		return false, false
	}
	target := derefNode(value)
	if target == nil {
		return false, true
	}
	switch target.Kind {
	case yaml.MappingNode:
		had := len(target.Content) > 0 || emptied[target]
		if !stripNode(secret, declaredSecret, target, path, budget, emptied) {
			return false, false
		}
		if had && len(target.Content) == 0 {
			emptied[target] = true
			return true, true
		}
	case yaml.SequenceNode:
		had := len(target.Content) > 0 || emptied[target]
		var kept []*yaml.Node
		for _, item := range target.Content {
			dropped, ok := stripMerge(secret, declaredSecret, item, path, budget, emptied)
			if !ok {
				return false, false
			}
			if dropped && declaredSecret(path) {
				continue
			}
			kept = append(kept, item)
		}
		target.Content = kept
		if had && len(target.Content) == 0 {
			emptied[target] = true
			return true, true
		}
	}
	return false, true
}

// scrub removes secrets from config.yaml and masks secret patterns in exported text files.
// Unparseable config.yaml files return an error with no bytes written so credentials are never leaked.
func scrub(cfg *config.Config, rel string, data []byte) ([]byte, error) {
	if rel == "config.yaml" {
		// Always strip config.yaml regardless of text encoding since the YAML parser accepts more encodings than text masking.
		stripped, err := Unkeyed(cfg, data)
		if err != nil {
			return nil, err
		}
		data = config.Recoded(stripped)
	}
	if !textFile(path.Base(rel)) || !utf8.Valid(data) {
		return data, nil
	}
	data = bytes.TrimPrefix(data, bom)
	// Redact profile-specific secret values before pattern-based masking.
	return []byte(redact.File(redact.Filled(cfg.Profile(), string(data)), true)), nil
}

// Export returns a .tar.gz archive of profile name without credentials or runtime trees, and its suggested file name.
func (p *Profiles) Export(name string) ([]byte, string, error) {
	exported, err := p.Exporting(name)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	if err := exported.Write(&buf); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), exported.File, nil
}

// Exported is a profile archive ready to be written: the profile it holds and the file name suggested for it.
type Exported struct {
	// Name is the profile and File the suggested file name, a base name ending in .tar.gz.
	Name, File string
	p          *Profiles
}

// Exporting checks that profile name exists and names its archive. Write produces the archive.
func (p *Profiles) Exporting(name string) (Exported, error) {
	canon, err := Canon(name)
	if err != nil {
		return Exported{}, err
	}
	if !p.Exists(canon) {
		return Exported{}, unknown(canon)
	}
	return Exported{Name: canon, File: canon + "-" + time.Now().Format("20060102-150405") + ".tar.gz", p: p}, nil
}

// Write writes the archive to w: a .tar.gz of the profile folder, its one top-level folder named for the profile, without credentials or
// runtime trees. A failure part of the way leaves part of an archive in w.
func (e Exported) Write(w io.Writer) error {
	canon, p := e.Name, e.p
	dir, settings := p.Dir(canon), p.config.In(canon)
	// The profile is the folder its path leads to, so a link or a junction at that path itself is followed. One inside the profile goes
	// into the archive as a link and is never entered.
	if followed := fsx.Resolved(dir); fsx.IsDir(followed) {
		dir = followed
	}
	kept := storesOf(settings)
	zw := gzip.NewWriter(w)
	tw := tar.NewWriter(zw)
	err := filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, at)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if unexportable(entry) || kept.store(rel) || !strings.Contains(rel, "/") && slices.Contains(runtimeTrees, rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(at)
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(at); err != nil {
				return err
			}
			// Archives store symlink targets with forward slashes for cross-platform extraction.
			link = filepath.ToSlash(link)
		}
		if info.Mode()&fs.ModeIrregular != 0 {
			// A junction goes into the archive as the link it stands for, and any other special file is left out.
			text, ok := fsx.LinkText(dir, at, info.Mode())
			if !ok {
				return nil
			}
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: canon + "/" + rel, Linkname: text, Mode: 0o777,
				ModTime: info.ModTime()})
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = canon + "/" + rel
		if info.IsDir() {
			header.Name += "/"
			return tw.WriteHeader(header)
		}
		if !info.Mode().IsRegular() {
			return tw.WriteHeader(header)
		}
		data, err := os.ReadFile(at)
		if err != nil {
			return err
		}
		if data, err = scrub(settings, rel, data); err != nil {
			return unkeyable(err, canon, "it cannot be exported without its keys", "export again")
		}
		header.Size = int64(len(data))
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = zw.Close()
	}
	return err
}

// SaveExport writes the archive of profile name to a file on this computer, in the first export folder ExportPath finds outside any git
// checkout, readable by this account alone, and returns the file's path.
func (p *Profiles) SaveExport(name string) (string, error) {
	exported, err := p.Exporting(name)
	if err != nil {
		return "", err
	}
	path, err := ExportPath(p.config.Dir(), exported.File)
	if err != nil {
		return "", err
	}
	part := path + ".part"
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", Worded("Could not write the archive " + path + ": " + failure(err) + ".")
	}
	err = exported.Write(file)
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(part, path)
	}
	if err != nil {
		os.Remove(part)
		if _, worded := errors.AsType[*ValueError](err); worded {
			return "", err
		}
		return "", Worded("Could not write the archive " + path + ": " + failure(err) + ".")
	}
	return path, nil
}

// inCheckout reports whether dir is inside a git working tree, and true when the path cannot be resolved.
func inCheckout(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	for at := fsx.Resolved(abs); ; at = filepath.Dir(at) {
		if fsx.Lexists(filepath.Join(at, ".git")) {
			return true
		}
		if filepath.Dir(at) == at {
			return false
		}
	}
}

// ExportPath returns where an export named file goes by default on this computer: in the first of the folders profile-exports of the
// settings folder root, ~/.icebath-profile-exports and icebath-profile-exports-<uid> of the temporary folder that is not inside a git
// checkout, where an archive could be committed by mistake. It makes that folder readable by this account alone, and refuses a folder
// that is a link or that another account owns.
func ExportPath(root, file string) (string, error) {
	// The file is a base name, never a path.
	if file = filepath.Base(file); file == "." || file == string(filepath.Separator) {
		return "", &ValueError{"The export has no archive file name, so it was not saved."}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", Worded("The home folder of this account is unknown, so the export has nowhere to go: " + failure(err) + ".")
	}
	dir := ""
	for _, candidate := range []string{filepath.Join(root, "profile-exports"), filepath.Join(home, ".icebath-profile-exports"),
		filepath.Join(os.TempDir(), fmt.Sprintf("icebath-profile-exports-%d", os.Getuid()))} {
		if !inCheckout(candidate) {
			dir = candidate
			break
		}
	}
	if dir == "" {
		return "", &ValueError{"Every export folder is inside a git checkout, where the archive could be committed by mistake, so it " +
			"was not saved. Move the settings folder or the home folder out of the checkout, or download the archive with " +
			"ProfileService.Export and save it yourself."}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", Worded("Could not make the export folder " + dir + ": " + failure(err) + ".")
	}
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return "", &ValueError{fmt.Sprintf("The export folder %s is a link, and icebath writes no archive through a link. Remove the link "+
			"and export again.", dir)}
	}
	if owner, ok := OwnerOf(dir); ok && owner != os.Getuid() {
		return "", &ValueError{fmt.Sprintf("The export folder %s belongs to another account, so icebath writes no archive there. Remove "+
			"the folder and export again.", dir)}
	}
	return filepath.Join(dir, file), nil
}

// memberPath validates and normalizes an archive entry path, rejecting paths that escape the destination directory.
func memberPath(name string) (string, error) {
	cleaned := path.Clean(strings.ReplaceAll(name, `\`, "/"))
	if path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || filepath.VolumeName(cleaned) != "" {
		return "", &ValueError{"The archive contains " + name + ", which points outside the archive, so nothing was imported."}
	}
	return cleaned, nil
}

// leadsInside reports whether a symlink in dir pointing to link stays inside root.
// It resolves via fsx.Leads (matching fsx.Relink) so symlinks, junctions, and fallback copies are validated
// against the same resolved destination. Symlink loops return false.
func leadsInside(dir, link, root string) bool {
	if fsx.Rooted(link) {
		return false
	}
	at, followed := fsx.Leads(dir, link)
	return followed && fsx.Within(at, fsx.Resolved(root))
}

// safeMode strips set-id/sticky bits and group/other write bits while ensuring owner read/write permissions.
func safeMode(mode int64) fs.FileMode {
	m := fs.FileMode(mode) & 0o755
	if m&0o100 == 0 {
		m &^= 0o111
	}
	return m | 0o600
}

// clearTarget removes target if it exists and is not a directory.
func clearTarget(target string) error {
	if info, err := os.Lstat(target); err == nil && !info.IsDir() {
		return os.Remove(target)
	}
	return nil
}

// escapes returns an error indicating an archive member points outside the extraction root.
func escapes(name string) error {
	return &ValueError{fmt.Sprintf("The archive contains %s, a symlink that points outside the archive, so nothing was imported.", name)}
}

// unpack extracts the .tar.gz archive data into dest as unpackFrom does.
func unpack(data []byte, dest string) (map[string]bool, error) {
	return unpackFrom(bytes.NewReader(data), dest)
}

// unpackFrom extracts the .tar.gz archive read from r into dest, validating symlink containment and disk space, and returns the top-level
// directory names.
func unpackFrom(r io.Reader, dest string) (map[string]bool, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, &ValueError{"This is not a valid .tar.gz archive: " + strs.Sentence(err.Error())}
	}
	root, err := fsx.Real(dest)
	if err != nil {
		return nil, err
	}
	space := room(root)
	tr := tar.NewReader(zr)
	tops := map[string]bool{}
	type made struct {
		path, name, top string
		at              time.Time
		// Link target text deferred for fallback creation
		text string
	}
	var links, dirs, stood []made
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &ValueError{"Cannot read the archive: " + strs.Sentence(err.Error())}
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		rel, err := memberPath(header.Name)
		if err != nil {
			return nil, err
		}
		if rel == "." {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(rel))
		// Verify the resolved parent directory stays inside root before creating anything.
		if !fsx.Within(fsx.Resolved(filepath.Dir(target)), root) {
			return nil, escapes(header.Name)
		}
		top, _, _ := strings.Cut(rel, "/")
		tops[top] = true
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if !fsx.Within(fsx.Resolved(target), root) {
				return nil, escapes(header.Name)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
			dirs = append(dirs, made{path: target, name: header.Name, at: header.ModTime})
		case tar.TypeReg, tar.TypeCont, tar.TypeGNUSparse:
			if space >= 0 {
				if header.Size > space {
					return nil, &ValueError{fmt.Sprintf("%s in the archive exceeds the available disk space.", header.Name)}
				}
				space -= header.Size
			}
			if err := clearTarget(target); err != nil {
				return nil, err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			err = out.Chmod(safeMode(header.Mode))
			if err == nil {
				_, err = io.Copy(out, tr)
			}
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
			if err == nil {
				err = os.Chtimes(target, header.ModTime, header.ModTime)
			}
			if err != nil {
				return nil, err
			}
		case tar.TypeSymlink:
			// Symlinks must stay within their top-level profile directory.
			if !leadsInside(filepath.Dir(target), header.Linkname, filepath.Join(root, top)) {
				return nil, escapes(header.Name)
			}
			if err := clearTarget(target); err != nil {
				return nil, err
			}
			if err := os.Symlink(header.Linkname, target); err != nil {
				if !fsx.LinkRefused(err) {
					return nil, err
				}
				// No symbolic link can be made here, so a junction or a copy stands for this one once every member is in place.
				stood = append(stood, made{path: target, name: header.Name, top: filepath.Join(root, top), text: header.Linkname})
				continue
			}
			links = append(links, made{path: target, name: header.Name, top: filepath.Join(root, top)})
		case tar.TypeLink:
			linked, err := memberPath(header.Linkname)
			if err != nil {
				return nil, escapes(header.Name)
			}
			// Resolve symlinks on the hardlink target to ensure it stays inside the profile directory.
			source := fsx.Resolved(filepath.Join(root, filepath.FromSlash(linked)))
			if !fsx.Within(source, filepath.Join(root, top)) {
				return nil, escapes(header.Name)
			}
			info, err := os.Lstat(source)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				return nil, &ValueError{fmt.Sprintf("%s in the archive is a hardlink to a non-file target.", header.Name)}
			}
			if have, err := os.Lstat(target); err != nil || !os.SameFile(info, have) {
				if err := clearTarget(target); err != nil {
					return nil, err
				}
				if err := os.Link(source, target); err != nil {
					return nil, err
				}
			}
			if err := os.Chmod(target, safeMode(header.Mode)); err != nil {
				return nil, err
			}
		default:
			return nil, &ValueError{fmt.Sprintf("%s in the archive is not a regular file, directory, or symlink.", header.Name)}
		}
	}
	// Re-check all symlinks after extraction in case later members replaced intermediate directories.
	var outside error
	for _, link := range links {
		text, err := os.Readlink(link.path)
		if err != nil || leadsInside(filepath.Dir(link.path), text, link.top) {
			continue
		}
		os.Remove(link.path)
		if outside == nil {
			outside = escapes(link.name)
		}
	}
	if outside != nil {
		return nil, outside
	}
	// Fallback entries for links that could not be created as symlinks run last once all targets exist
	// and no subsequent archive entry can alter their resolved destination.
	var left []waiting
	for _, link := range stood {
		switch {
		case fsx.Lexists(link.path):
			// A later member of the archive took the link's place.
		case !leadsInside(filepath.Dir(link.path), link.text, link.top):
			return nil, escapes(link.name)
		default:
			left = append(left, waiting{text: link.text, at: link.path})
		}
	}
	if err := placeLinks(left); err != nil {
		return nil, err
	}
	slices.SortFunc(dirs, func(a, b made) int { return strings.Compare(b.path, a.path) })
	for _, dir := range dirs {
		if info, err := os.Lstat(dir.path); err == nil && info.IsDir() {
			os.Chtimes(dir.path, dir.at, dir.at)
		}
	}
	return tops, nil
}

// Import extracts the profile archive data into a new profile directory (named by name or the archive root folder) and applies storage
// permissions. allow, when set, refuses the resolved profile name before anything is written, for a caller that may create only some.
func (p *Profiles) Import(ctx context.Context, data []byte, name string, allow func(target string) error) (string, error) {
	return p.importFrom(ctx, bytes.NewReader(data), name, allow)
}

// ImportFile is Import for the profile archive at path on this computer, such as one a client uploaded.
func (p *Profiles) ImportFile(ctx context.Context, path, name string, allow func(target string) error) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", Worded("Could not read the archive " + path + ": " + failure(err) + ".")
	}
	defer file.Close()
	return p.importFrom(ctx, file, name, allow)
}

// importFrom is Import for the profile archive read from r.
func (p *Profiles) importFrom(ctx context.Context, r io.Reader, name string, allow func(target string) error) (string, error) {
	if err := p.ensure(p.root(), Settled(p.config)); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(p.root(), ".import-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	tops, err := unpackFrom(r, staging)
	if err != nil {
		return "", err
	}
	root := ""
	if len(tops) == 1 {
		for top := range tops {
			root = top
		}
	}
	inferred := name
	if inferred == "" {
		inferred = root
	}
	if inferred == "" {
		return "", &ValueError{"Cannot determine the profile name from the archive. Import it again and specify a name."}
	}
	if root == "" {
		return "", &ValueError{"A profile archive must contain exactly one top-level directory."}
	}
	canon, err := Canon(inferred)
	if err != nil {
		return "", err
	}
	if allow != nil {
		if err := allow(canon); err != nil {
			return "", err
		}
	}
	if canon == Default {
		return "", &ValueError{fmt.Sprintf("Cannot import an archive as default, the built-in profile in %s. Specify a "+
			"different name.", p.Dir(Default))}
	}
	dir := p.Dir(canon)
	extracted := filepath.Join(staging, root)
	if !fsx.IsDir(extracted) {
		return "", &ValueError{"Top-level archive directory " + root + " is missing or not a directory."}
	}
	for _, tree := range runtimeTrees {
		if err := os.RemoveAll(filepath.Join(extracted, tree)); err != nil {
			return "", err
		}
	}
	for _, file := range []string{"config.yaml", ".env"} {
		if info, err := os.Lstat(filepath.Join(extracted, file)); err == nil && info.Mode().IsRegular() {
			if err := os.Chmod(filepath.Join(extracted, file), 0o600); err != nil {
				return "", err
			}
		}
	}
	check := func() error {
		if fsx.Lexists(dir) {
			return taken(canon)
		}
		return nil
	}
	_, err = p.act(ctx, actCreate, []string{canon}, "", Asking{}, check, func() (bool, error) {
		if err := os.Rename(extracted, dir); err != nil {
			return true, err
		}
		rejoined(dir, extracted)
		return true, nil
	})
	if err != nil {
		return "", err
	}
	p.secureProfile(filepath.Base(dir))
	return dir, nil
}
