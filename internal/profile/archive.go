package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Profile credential stores excluded from exports, archives, and distributions.
var credentialStores = []string{"auth.json", ".env", "auth/google_oauth.json", ".op.env", "npmrc", ".anthropic_oauth.json", "google_token.json",
	"google_oauth_pending.json", "google_client_secret.json", "google_chat_user_tokens", "google_chat_user_client_secret.json",
	"google_chat_user_oauth_pending.json", "google_chat_user_token.json", "google_chat_user_oauth_pending", "slack_tokens.json",
	"webhook_subscriptions.json", "webhooks", "teams_pipeline_store.json", "mcp-tokens", "vault", "browser-profile", "browser_auth", "bot-desktop", "webapp",
	"browser-profiles", "browser_profiles", "pairing", "platforms/pairing", "feishu_comment_pairing.json", "whatsapp/session",
	"platforms/whatsapp/session", "matrix/store", "platforms/matrix/store", "workspace/meetings/node_token.json", "weixin/accounts",
	".copilot_jwt.json", "proxy", "chrome-debug", "home", "backups", "state-snapshots", "server.bin",
	"bws_cache.json", "bws_cache.enc.json", "op_cache.json", "photon-sidecar.json", "cache/bws_cache.json", "cache/bws_cache.enc.json",
	"cache/op_cache.json", "runtime/photon-sidecar.json",
	".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", ".config/gh", ".config/gcloud", ".envrc"}

// Backup copies of credential stores at the profile root.
var storeCopy = regexp.MustCompile(`^(?:auth\.json\..+|\.env\.bak.*|config\.yaml\.(?:bak-\d{8}t\d{6}z(?:\.\d+)?|bak\.\d+|corrupt\..*|bak-pre-migrate-.*))$`)

// Host-local runtime directories excluded from profile exports and copies.
var runtimeTrees = map[string]bool{"installs": true, "tools": true, "cache": true}

// File extensions scanned for secret redaction during export.
var textSuffixes = map[string]bool{".md": true, ".txt": true, ".yaml": true, ".yml": true, ".json": true, ".jsonl": true, ".toml": true, ".ini": true,
	".cfg": true, ".conf": true, ".py": true, ".sh": true, ".bash": true, ".zsh": true, ".js": true, ".ts": true, ".tsx": true, ".jsx": true,
	".css": true, ".html": true, ".xml": true, ".csv": true}

func folded(parts []string) []string {
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = strings.ToLower(part)
	}
	return out
}

// private reports whether parts points to or inside a credential store or a root credential backup.
func private(parts []string) bool {
	parts = folded(parts)
	if len(parts) == 1 && storeCopy.MatchString(parts[0]) {
		return true
	}
	for _, store := range credentialStores {
		storeParts := strings.Split(strings.ToLower(store), "/")
		if len(storeParts) <= len(parts) && slices.Equal(storeParts, parts[:len(storeParts)]) {
			return true
		}
	}
	return false
}

// credentialStore reports whether rel (slash-separated) is a credential store or backup excluded from exports.
func credentialStore(rel string) bool {
	return private(parts(rel)) || buried(parts(rel))
}

// buriedStores lists credential stores excluded from exports at any depth in a profile.
var buriedStores = []string{"auth.json", ".env", "bot-desktop", ".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", ".config/gh", ".config/gcloud",
	".envrc"}

// buried reports whether parts ends with any entry in buriedStores.
func buried(parts []string) bool {
	for _, store := range buriedStores {
		storeParts := strings.Split(store, "/")
		if len(storeParts) <= len(parts) && slices.Equal(parts[len(parts)-len(storeParts):], storeParts) {
			return true
		}
	}
	return false
}

// holdsStore reports whether a credential store exists below parts.
func holdsStore(parts []string) bool {
	parts = folded(parts)
	for _, store := range credentialStores {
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
	mode := entry.Type()
	return !(mode.IsRegular() || mode.IsDir() || mode&fs.ModeSymlink != 0)
}

// copyTree copies src to dst preserving symlinks and permissions, omitting entries for which skip returns true.
func copyTree(src, dst string, skip func(rel string, entry fs.DirEntry) bool) error {
	return filepath.WalkDir(src, func(at string, entry fs.DirEntry, err error) error {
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
			return os.Symlink(link, target)
		case entry.IsDir():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		return fsx.Copy(at, target)
	})
}

// parts splits a slash-separated relative path into components.
func parts(rel string) []string {
	return strings.Split(rel, "/")
}

// textFile reports whether name is a text file eligible for secret redaction during export.
func textFile(name string) bool {
	lower := strings.ToLower(name)
	return name == ".cursorrules" || strings.HasSuffix(lower, ".env.example") || strings.HasPrefix(lower, "config.yaml.") || textSuffixes[path.Ext(lower)]
}

// Key names treated as credentials when matching YAML fields.
var (
	secretNames    = []string{"api_key", "apikey", "key", "token", "access_token", "refresh_token", "id_token", "secret", "client_secret", "password", "passwd", "authorization", "private_key", "bearer", "jwt"}
	secretEndings  = []string{"_api_key", "_token", "_secret", "_password", "_key", "_access_key"}
	secretBlocking = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
)

func secretName(key string) bool {
	leaf := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	return slices.Contains(secretNames, leaf) || slices.ContainsFunc(secretEndings, func(ending string) bool { return strings.HasSuffix(leaf, ending) })
}

// credential reports whether value under key is a credential (a secret setting or secret-named scalar, excluding empty/null/env-var references).
func credential(cfg *config.Config, key string, value *yaml.Node) bool {
	// Resolve YAML aliases to their underlying node.
	if value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	if value.Kind == yaml.ScalarNode && (value.Value == "" || value.Tag == "!!null" || secretBlocking.MatchString(value.Value)) {
		return false
	}
	if _, setting, known := cfg.Setting(key); known {
		return setting.Secret
	}
	leaf := key[strings.LastIndex(key, ".")+1:]
	return value.Kind != yaml.MappingNode && secretName(leaf)
}

// stripSecrets removes credential keys recursively from mapping while preserving remaining key order.
func stripSecrets(cfg *config.Config, mapping *yaml.Node, prefix string) {
	for i := 0; i+1 < len(mapping.Content); {
		key, value := mapping.Content[i].Value, mapping.Content[i+1]
		if prefix != "" {
			key = prefix + "." + key
		}
		if credential(cfg, key, value) {
			mapping.Content = slices.Delete(mapping.Content, i, i+2)
			continue
		}
		if value.Kind == yaml.MappingNode {
			stripSecrets(cfg, value, key)
		}
		i += 2
	}
}

// scrub removes secrets from config.yaml and masks secret patterns in exported text files.
func scrub(cfg *config.Config, rel string, data []byte) []byte {
	if !textFile(path.Base(rel)) || !utf8.Valid(data) {
		return data
	}
	data = bytes.TrimPrefix(data, bom)
	if rel == "config.yaml" {
		if stripped, err := config.Without(data, func(settings *yaml.Node) { stripSecrets(cfg, settings, "") }); err == nil {
			data = stripped
		}
	}
	// Redact profile-specific secret values before pattern-based masking.
	return []byte(redact.File(redact.Filled(cfg.Profile(), string(data)), true))
}

// Export writes a .tar.gz archive of profile name without credentials or runtime trees, returning the bytes and suggested filename.
func (p *Profiles) Export(name string) ([]byte, string, error) {
	canon, err := Canon(name)
	if err != nil {
		return nil, "", err
	}
	if !p.Exists(canon) {
		return nil, "", unknown(canon)
	}
	dir, settings := p.Dir(canon), p.config.In(canon)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	err = filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, at)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if unexportable(entry) || credentialStore(rel) || !strings.Contains(rel, "/") && runtimeTrees[rel] {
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
		data = scrub(settings, rel, data)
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
	if err != nil {
		return nil, "", err
	}
	return buf.Bytes(), canon + "-" + time.Now().Format("20060102-150405") + ".tar.gz", nil
}

// memberPath validates and normalizes an archive entry path, rejecting paths that escape the destination directory.
func memberPath(name string) (string, error) {
	cleaned := path.Clean(strings.ReplaceAll(name, `\`, "/"))
	if path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || filepath.VolumeName(cleaned) != "" {
		return "", &ValueError{"The archive contains " + name + ", which points outside the archive, so nothing was imported."}
	}
	return cleaned, nil
}

// leadsInside reports whether symlink target link inside dir stays within root when resolved step by step.
func leadsInside(dir, link, root string) bool {
	if filepath.IsAbs(link) || strings.HasPrefix(link, "/") || strings.HasPrefix(link, `\`) || filepath.VolumeName(link) != "" {
		return false
	}
	at := fsx.Resolved(dir)
	for _, part := range strings.FieldsFunc(link, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch part {
		case ".":
		case "..":
			at = filepath.Dir(at)
		default:
			at = fsx.Resolved(filepath.Join(at, part))
		}
	}
	return fsx.Within(at, root)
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

// unpack extracts a .tar.gz profile archive into dest, validating symlink containment and disk space, and returns the top-level directory names.
func unpack(data []byte, dest string) (map[string]bool, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, &ValueError{"This is not a valid profile archive (.tar.gz): " + strs.Sentence(err.Error())}
	}
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return nil, err
	}
	space := room(root)
	tr := tar.NewReader(zr)
	tops := map[string]bool{}
	type made struct {
		path, name, top string
		at              time.Time
	}
	var links, dirs []made
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &ValueError{"Cannot read the profile archive: " + strs.Sentence(err.Error())}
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
				return nil, err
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
	slices.SortFunc(dirs, func(a, b made) int { return strings.Compare(b.path, a.path) })
	for _, dir := range dirs {
		if info, err := os.Lstat(dir.path); err == nil && info.IsDir() {
			os.Chtimes(dir.path, dir.at, dir.at)
		}
	}
	return tops, nil
}

// Import extracts a profile archive into a new profile directory (named by name or the archive root folder) and applies storage permissions.
func (p *Profiles) Import(data []byte, name string) (string, error) {
	if err := p.ensure(p.root(), Settled(p.config)); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(p.root(), ".import-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	tops, err := unpack(data, staging)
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
	if canon == Default {
		return "", &ValueError{fmt.Sprintf("Cannot import an archive as default, the built-in profile in %s. Specify a "+
			"different name.", p.Dir(Default))}
	}
	dir := p.Dir(canon)
	extracted := filepath.Join(staging, root)
	if !fsx.IsDir(extracted) {
		return "", &ValueError{"Top-level archive directory " + root + " is missing or not a directory."}
	}
	for tree := range runtimeTrees {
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
	_, err = p.act(actCreate, []string{canon}, "", Asking{}, check, func() (bool, error) {
		return true, os.Rename(extracted, dir)
	})
	if err != nil {
		return "", err
	}
	p.secureProfile(filepath.Base(dir))
	return dir, nil
}

// SaveArchive writes a profile archive to output (normalized to .tar.gz) or to the default export path for file.
func SaveArchive(data []byte, file, output string) (string, error) {
	if output == "" {
		root, _, err := Home()
		if err != nil {
			return "", err
		}
		if output, err = ExportPath(root, file); err != nil {
			return "", err
		}
	} else {
		output = strings.TrimSuffix(strings.TrimSuffix(filepath.Clean(fsx.ExpandHome(output)), ".tar.gz"), ".tgz") + ".tar.gz"
	}
	if abs, err := filepath.Abs(output); err == nil {
		output = abs
	}
	return output, fsx.Write(output, data, 0o600)
}

// inCheckout reports whether dir is inside a git working tree, returning true if the path cannot be resolved.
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

// ExportPath returns the default destination path for file outside any git repository, rejecting symlinks or foreign-owned export directories.
func ExportPath(root, file string) (string, error) {
	// Restrict file to a base name, never a path.
	if file = filepath.Base(file); file == "." || file == string(filepath.Separator) {
		return "", &ValueError{"The export is missing an archive filename. Specify a filename."}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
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
		return "", &ValueError{"All default export directories are inside a git repository, where archives could be committed by mistake. " +
			"Specify an output path outside the repository, such as ~/profile.tar.gz."}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return "", &ValueError{fmt.Sprintf("Export directory %s is a symlink, and icebath will not write an archive through a symlink. Specify a "+
			"file path.", dir)}
	}
	if owner, ok := OwnerOf(dir); ok && owner != os.Getuid() {
		return "", &ValueError{fmt.Sprintf("Export directory %s belongs to another user, so icebath will not write an archive there. Specify a "+
			"file path.", dir)}
	}
	return filepath.Join(dir, file), nil
}
