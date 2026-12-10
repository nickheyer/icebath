package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// sendable lists file extensions eligible for bare-path attachment detection in agent replies.
var sendable = strings.Fields("png jpg jpeg gif webp bmp tiff svg mp4 mov avi mkv webm 3gp mp3 m2a wav ogg opus m4a flac pdf docx doc " +
	"odt rtf txt md epub xlsx xls ods csv tsv json xml yaml yml kmz kml geojson gpx pptx ppt odp key zip tar gz tgz bz2 xz 7z rar apk ipa " +
	"html htm")

// keptBack lists sensitive stores in icebath and profile directories that cannot be sent to chats.
var keptBack = []string{"credentials", "config.yaml", "google_token.json", "google_oauth_pending.json", "pairing", "mcp-tokens", "webapp",
	"browser-profile", "vault", "proxy", "sessions", "sessions.db", "sessions.db-wal", "sessions.db-shm", "sessions.db-journal", "state.db",
	"state.db-wal", "state.db-shm", "state.db-journal"}

// mediaCaches lists profile subdirectories allowed even when strict sending is enabled.
var mediaCaches = []string{mediacache.Images, mediacache.Sounds, mediacache.Videos, mediacache.Documents, mediacache.Screenshots,
	generation.Generated}

// scanPiece and scanOverlap bound chunked secret scanning across large text files.
const (
	scanPiece   = 1 << 20
	scanOverlap = 8 << 10
)

// Retention caps for route file history, file inspection cache, and digest calculation.
const (
	sentKept   = 64
	lookedKept = 512
	digestMost = 64 << 20
)

// sentFile records metadata and an optional content digest prefix for a file exchanged in a chat.
type sentFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Given   bool   `json:"given,omitempty"`
}

// stamped builds a sentFile descriptor for path, returning false if it is not a regular file.
func stamped(cfg *config.Config, path string) (sentFile, bool) {
	resolved := fsx.Resolved(path)
	version, still := fsx.Settled(resolved)
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return sentFile{}, false
	}
	stamp := sentFile{Path: resolved, Size: info.Size()}
	if still {
		stamp.Version = version
	}
	dir := cfg.ProfileDir(cfg.Profile())
	for _, cache := range []string{mediacache.Images, mediacache.Sounds, mediacache.Videos, mediacache.Documents} {
		if fsx.Within(resolved, fsx.Resolved(filepath.Join(dir, filepath.FromSlash(cache)))) {
			if digest := hashed(filepath.Base(resolved)); digest != "" {
				stamp.Version, stamp.Digest = "", digest
			}
		}
	}
	return stamp, true
}

// hashed extracts the 16-hex-digit digest prefix from a media-cache filename, or empty if absent.
func hashed(name string) string {
	_, rest, ok := strings.Cut(name, "_")
	if !ok || len(rest) < 16 || strings.Trim(rest[:16], "0123456789abcdef") != "" {
		return ""
	}
	return rest[:16]
}

// digested populates the content digest prefix for stamp when missing and within digestMost.
func digested(stamp sentFile) sentFile {
	if stamp.Digest != "" || stamp.Size > digestMost {
		return stamp
	}
	if whole, err := fsx.Digest(stamp.Path); err == nil && len(whole) >= 16 {
		stamp.Digest = whole[:16]
	}
	return stamp
}

// has reports whether had already contains an identical file by version or content digest.
func has(had []sentFile, stamp sentFile) bool {
	if slices.ContainsFunc(had, func(kept sentFile) bool {
		return kept.Path == stamp.Path && kept.Size == stamp.Size && kept.Version != "" && kept.Version == stamp.Version
	}) {
		return true
	}
	if !slices.ContainsFunc(had, func(kept sentFile) bool { return kept.Digest != "" && kept.Size == stamp.Size }) {
		return false
	}
	stamp = digested(stamp)
	return stamp.Digest != "" && slices.ContainsFunc(had, func(kept sentFile) bool {
		return kept.Digest == stamp.Digest && kept.Size == stamp.Size
	})
}

// stamps collects sentFile descriptors for all local files in the slice.
func stamps(cfg *config.Config, files []File, gave bool) []sentFile {
	var out []sentFile
	for _, file := range files {
		if file.Path == "" {
			continue
		}
		if stamp, ok := stamped(cfg, file.Path); ok {
			stamp = digested(stamp)
			stamp.Given = gave
			out = append(out, stamp)
		}
	}
	return out
}

// sentFiles maps reply file paths to pre-send file descriptors so modified files are not marked delivered.
type sentFiles map[string]sentFile

func sentFilesOf(cfg *config.Config, named []File) sentFiles {
	out := sentFiles{}
	for _, file := range named {
		if file.Path == "" {
			continue
		}
		if stamp, ok := stamped(cfg, file.Path); ok && (stamp.Version != "" || stamp.Digest != "") {
			out[file.Path] = digested(stamp)
		}
	}
	return out
}

// reached returns descriptors from s for delivered files unchanged on disk during sending.
func (s sentFiles) reached(delivered []File) []sentFile {
	var out []sentFile
	for _, file := range delivered {
		if stamp, ok := s[file.Path]; ok && (stamp.Version == "" || fsx.Version(stamp.Path) == stamp.Version) {
			out = append(out, stamp)
		}
	}
	return out
}

// joined appends added entries to had, preserving Given flags and capping length at sentKept.
func joined(had, added []sentFile) []sentFile {
	for _, stamp := range added {
		if i := slices.IndexFunc(had, func(kept sentFile) bool { return kept.Path == stamp.Path }); i >= 0 {
			stamp.Given = stamp.Given || had[i].Given
			had = slices.Delete(had, i, i+1)
		}
		had = append(had, stamp)
	}
	return had[max(len(had)-sentKept, 0):]
}

// given filters had to files originally sent by chat participants.
func given(had []sentFile) []sentFile {
	return slices.DeleteFunc(slices.Clone(had), func(kept sentFile) bool { return !kept.Given })
}

// remember records files sent to or received in chat across matching routes.
func (g *Gateway) remember(ctx context.Context, link *Link, chat Chat, added []sentFile) {
	if len(added) == 0 {
		return
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	for _, r := range routes {
		r.mu.Lock()
		there := r.Profile == link.Profile() && r.Platform == link.Platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread
		if there {
			r.Files = joined(r.Files, added)
		}
		r.mu.Unlock()
		if !there {
			continue
		}
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not save chat file list")
		}
	}
}

// answering records files attached to an incoming user message so replies do not re-send them by bare path.
func (g *Gateway) answering(ctx context.Context, link *Link, r *route, files []File) {
	added := stamps(link.Config, files, true)
	if len(added) == 0 {
		return
	}
	r.mu.Lock()
	r.Files = joined(r.Files, added)
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Debug().Str("chat", r.chat().ID).Err(err).Msg("Could not save chat file list")
	}
}

// Reset bot-sent file tracking at the start of a new reply while keeping user-sent files.
func (g *Gateway) afresh(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	kept := given(r.Files)
	changed := len(kept) != len(r.Files)
	r.Files = kept
	r.mu.Unlock()
	if !changed {
		return
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Debug().Str("chat", r.chat().ID).Err(err).Msg("Could not save chat file list")
	}
}

// reachedOf maps delivered files back to the original File entries named in the reply.
func reachedOf(posted, files, named []File) []File {
	var out []File
	for _, file := range posted {
		if i := slices.IndexFunc(files, func(one File) bool { return file.Path != "" && one.Path == file.Path }); i >= 0 && i < len(named) {
			out = append(out, named[i])
		}
	}
	return out
}

// Format a rejected file's path or name as inline code for chat error notices.
func whence(file File, files, named []File) string {
	called := file.Name
	if origin := reachedOf([]File{file}, files, named); len(origin) == 1 && origin[0].Path != "" {
		called = origin[0].Path
	}
	if called == "" || strings.Contains(called, "`") {
		return called
	}
	return "`" + called + "`"
}

// bare converts sendable bare file paths in markdown (outside code and MEDIA: tags) into MEDIA: attachments.
func (g *Gateway) bare(ctx context.Context, link *Link, r *route, session, markdown string) string {
	cfg := link.Config
	if !cfg.GetBool(gatewayconfig.NamedFiles) {
		return markdown
	}
	mentions := fsx.Mentions(markdown, sendable...)
	if len(mentions) == 0 {
		return markdown
	}
	tags := mediaTag.FindAllStringIndex(markdown, -1)
	sandboxed := g.terminal != nil && g.terminal.Sandboxed(cfg)
	sandbox, release := g.leased(ctx, cfg, session)
	defer release()
	r.mu.Lock()
	had := slices.Clone(r.Files)
	r.mu.Unlock()
	// Map reply paths to resolved host paths (empty string means skipped).
	hosts := map[string]string{}
	var files []string
	var cut []cutout
	for _, mention := range mentions {
		if slices.ContainsFunc(tags, func(tag []int) bool { return tag[0] <= mention.Start && mention.Start < tag[1] }) {
			continue
		}
		host, known := hosts[mention.Named]
		if !known {
			host = g.nameable(ctx, link, sandboxed, sandbox, mention, had)
			hosts[mention.Named] = host
			if host != "" && !slices.Contains(files, host) {
				files = append(files, host)
			}
		}
		if host == "" {
			continue
		}
		// If a markdown link's label repeats the stripped path, remove only the link target.
		piece := linked(markdown, mention.Start, mention.End)
		if len(cut) > 0 && piece.start < cut[len(cut)-1].end {
			piece = cutout{start: mention.Start, end: mention.End}
		}
		cut = append(cut, piece)
	}
	if len(files) == 0 {
		return markdown
	}
	var text strings.Builder
	at := 0
	for _, piece := range cut {
		text.WriteString(markdown[at:piece.start] + piece.with)
		at = piece.end
	}
	text.WriteString(markdown[at:])
	lines := []string{strings.TrimSpace(blank.ReplaceAllString(text.String(), "\n\n"))}
	for _, file := range files {
		lines = append(lines, "MEDIA:"+tagged(file))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// cutout marks a markdown range [start:end] to replace with replacement text.
type cutout struct {
	start, end int
	with       string
}

// linked returns the cutout for a bare path or its enclosing markdown link or image syntax.
func linked(markdown string, start, end int) cutout {
	plain := cutout{start: start, end: end}
	if !strings.HasSuffix(markdown[:start], "](") || !strings.HasPrefix(markdown[end:], ")") {
		return plain
	}
	open := strings.LastIndexAny(markdown[:start-2], "[\n")
	if open < 0 || markdown[open] != '[' || strings.Contains(markdown[open+1:start-2], "]") {
		return plain
	}
	words := markdown[open+1 : start-2]
	if open > 0 && markdown[open-1] == '!' {
		open--
	}
	return cutout{start: open, end: end + 1, with: words}
}

// nameable resolves a bare file mention to a sendable host path, logging and returning empty if blocked or already in chat.
func (g *Gateway) nameable(ctx context.Context, link *Link, sandboxed bool, sandbox func() *terminal.Lease, mention fsx.Mention,
	had []sentFile) string {
	cfg := link.Config
	host, why := mention.Path, ""
	if sandboxed {
		host, why = g.hosted(ctx, cfg, sandbox, mention.Named)
	}
	switch {
	case why != "":
	case !fsx.IsFile(host):
		why = "there is no such file."
	default:
		why = strs.Filled(g.unreadable(cfg, host), g.barred(cfg, host))
	}
	if why != "" {
		link.Log().Info().Str("path", mention.Named).Str("reason", why).
			Msg("Leaving bare path as text because file cannot be sent")
		return ""
	}
	if stamp, ok := stamped(cfg, host); ok && has(had, stamp) {
		link.Log().Info().Str("path", mention.Named).Msg("Leaving bare path as text because chat already has file")
		return ""
	}
	return host
}

// tagged formats path for a MEDIA: directive, quoting paths that contain spaces.
func tagged(path string) string {
	if strings.ContainsAny(path, " \t") {
		return quoted(path)
	}
	return path
}

// sendMost is the 2 GiB maximum size for staging local files to send.
const sendMost = 2 << 30

// barred checks whether a local file's location or contents block sending it to a chat.
func (g *Gateway) barred(cfg *config.Config, path string) string {
	resolved := fsx.Resolved(path)
	if why := g.placeBarred(cfg, resolved); why != "" {
		return why
	}
	return g.inspected(resolved)
}

// Unsendable validates path, stages a checked copy in the media cache for sending, and returns an error reason if blocked.
func (g *Gateway) Unsendable(cfg *config.Config, path string) (runner.Sendable, string) {
	resolved := fsx.Resolved(path)
	if why := g.placeBarred(cfg, resolved); why != "" {
		return runner.Sendable{}, why
	}
	name := filepath.Base(path)
	var copied mediacache.Kept
	for try := 0; ; try++ {
		made, err := mediacache.Copy(cfg, resolved, name, sendMost)
		var large *mediacache.TooLargeError
		var room *mediacache.NoRoomError
		switch {
		case errors.As(err, &large):
			return runner.Sendable{}, "it is larger than the " + strs.Size(float64(sendMost)) + " limit for sent files."
		case errors.As(err, &room):
			return runner.Sendable{}, strs.Lower(strs.Full(room.Error()))
		case err != nil:
			return runner.Sendable{}, strs.Lower(strs.Full(err.Error()))
		}
		// Retry if a concurrent release removed the copy before keepCopy incremented its refcount.
		if g.keepCopy(made.Path) {
			copied = made
			break
		}
		if try == 2 {
			return runner.Sendable{}, "its staged copy was removed during validation, so it cannot be sent."
		}
	}
	if why := secretive(copied.Path); why != "" {
		g.dropCopy(cfg, copied.Path, true)
		return runner.Sendable{}, why
	}
	return runner.Sent(copied.Path, name, copied.Size, func() { g.dropCopy(cfg, copied.Path, true) }), ""
}

// keepCopy increments the in-process reference count for a staged file copy, returning false if missing.
func (g *Gateway) keepCopy(path string) bool {
	g.copying.Lock()
	defer g.copying.Unlock()
	if !fsx.IsFile(path) {
		return false
	}
	if g.copiesHeld == nil {
		g.copiesHeld = map[string]int{}
	}
	g.copiesHeld[path]++
	return true
}

// dropCopy decrements the reference count for a staged file copy and deletes it when unused unless retained.
func (g *Gateway) dropCopy(cfg *config.Config, path string, remove bool) {
	g.copying.Lock()
	defer g.copying.Unlock()
	if _, held := g.copiesHeld[path]; !held {
		return
	}
	if g.copiesHeld[path]--; g.copiesHeld[path] > 0 {
		return
	}
	delete(g.copiesHeld, path)
	if remove {
		mediacache.Uncopy(cfg, path)
	}
}

// sealedFiles tracks staged copies and rejection reasons for files attached to an outgoing reply.
type sealedFiles struct {
	files    []File
	copies   map[string]string
	withheld map[string]string
	held     []string
}

// sealFiles reuses existing staged copies or stages new ones via Unsendable, marking blocked files as Documents.
func (g *Gateway) sealFiles(cfg *config.Config, named []File, kept map[string]string) sealedFiles {
	out := sealedFiles{files: slices.Clone(named), copies: map[string]string{}, withheld: map[string]string{}}
	for i, file := range named {
		if file.Path == "" {
			continue
		}
		if copied := kept[file.Path]; copied != "" && mediacache.Copied(cfg, copied) && g.keepCopy(copied) {
			out.files[i].Path, out.copies[file.Path], out.held = copied, copied, append(out.held, copied)
			if info, err := os.Stat(copied); err == nil {
				out.files[i].Size = info.Size()
			}
			continue
		}
		copied, why := g.Unsendable(cfg, file.Path)
		if why != "" {
			out.files[i].Kind, out.withheld[file.Path] = Document, why
			continue
		}
		out.files[i].Path, out.files[i].Size = copied.Path, copied.Size
		out.copies[file.Path], out.held = copied.Path, append(out.held, copied.Path)
	}
	return out
}

// unseal releases staged file copy references after a send attempt, deleting unused copies unless keep is true.
func (g *Gateway) unseal(cfg *config.Config, sealed sealedFiles, keep bool) {
	for _, path := range sealed.held {
		g.dropCopy(cfg, path, !keep)
	}
}

// placeBarred returns a rejection reason if resolved is outside allowed locations or inside a restricted directory.
func (g *Gateway) placeBarred(cfg *config.Config, resolved string) string {
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "there is no such file."
	}
	if foreign(cfg, resolved) {
		return "it is in another profile's directory."
	}
	roots := sendableRoots(cfg)
	homes := homesOf(cfg)
	lifting := slices.Concat(roots, homes, []string{fsx.Resolved(cfg.Dir())})
	for _, denied := range deniedHere(cfg, homes) {
		if fsx.Within(resolved, denied) && !slices.ContainsFunc(lifting, func(root string) bool {
			return fsx.Within(resolved, root) && fsx.Within(root, denied)
		}) {
			return "files in restricted directories cannot be sent."
		}
	}
	if cfg.GetBool(gatewayconfig.StrictFiles) && !slices.ContainsFunc(roots, func(root string) bool { return fsx.Within(resolved, root) }) {
		window := cfg.GetDuration(gatewayconfig.RecentWindow)
		if !cfg.GetBool(gatewayconfig.RecentFiles) || window <= 0 || time.Since(info.ModTime()) > window {
			return "strict sending is on, and it is outside the allowed send folders."
		}
	}
	return ""
}

// foreign reports whether resolved lies inside a different profile's directory.
func foreign(cfg *config.Config, resolved string) bool {
	if fsx.Within(resolved, fsx.Resolved(cfg.ProfileDir(cfg.Profile()))) {
		return false
	}
	folder := filepath.Dir(cfg.ProfileDir(cfg.Profile()))
	if fsx.Within(resolved, fsx.Resolved(folder)) {
		return true
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return fsx.Within(resolved, fsx.Resolved(filepath.Join(folder, entry.Name())))
	})
}

// sendableRoots returns resolved media cache and configured sendable directory paths for cfg.
func sendableRoots(cfg *config.Config) []string {
	dir := cfg.ProfileDir(cfg.Profile())
	var out []string
	for _, cache := range mediaCaches {
		out = append(out, fsx.Resolved(filepath.Join(dir, filepath.FromSlash(cache))))
	}
	for _, folder := range cfg.GetStringSlice(gatewayconfig.SendableFolders) {
		if folder = fsx.ExpandHome(strings.TrimSpace(folder)); filepath.IsAbs(folder) {
			out = append(out, fsx.Resolved(folder))
		}
	}
	return out
}

// homesOf returns the local home folders with symlinks resolved. Files in their key folders are never sent to a chat. The folders are the
// user's home, the home folder used by the profile's commands, and the profile's home folder when it exists.
func homesOf(cfg *config.Config) []string {
	user, _ := os.UserHomeDir()
	var out []string
	for _, home := range []string{user, terminal.RealHome(cfg, nil), filepath.Join(cfg.ProfileDir(cfg.Profile()), "home")} {
		if home == "" || !fsx.IsDir(home) {
			continue
		}
		if resolved := fsx.Resolved(home); !slices.Contains(out, resolved) {
			out = append(out, resolved)
		}
	}
	return out
}

// deniedHere returns the paths with symlinks resolved that are blocked as sources for files sent to a chat: system folders, key and
// password folders in home directories, and stores in the shared icebath and profile folders that contain keys, sign-ins, settings,
// and sessions.
func deniedHere(cfg *config.Config, homes []string) []string {
	var out []string
	for _, folder := range terminal.KeptFolders {
		out = append(out, fsx.Resolved(folder))
	}
	for _, home := range homes {
		for _, kept := range terminal.KeyFolders {
			out = append(out, fsx.Resolved(filepath.Join(home, filepath.FromSlash(kept))))
		}
	}
	for _, dir := range []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile())} {
		for _, store := range slices.Concat(terminal.CredentialStores, keptBack) {
			out = append(out, fsx.Resolved(filepath.Join(dir, filepath.FromSlash(store))))
		}
	}
	return out
}

// inspected checks file contents for secrets, caching results by settled file version.
func (g *Gateway) inspected(path string) string {
	version, still := fsx.Settled(path)
	key := path + "\x00" + version
	if still && version != "" {
		g.looking.Lock()
		why, known := g.looked[key]
		g.looking.Unlock()
		if known {
			return why
		}
	}
	why := secretive(path)
	if !still || version == "" {
		return why
	}
	g.looking.Lock()
	if g.looked == nil || len(g.looked) >= lookedKept {
		g.looked = map[string]string{}
	}
	g.looked[key] = why
	g.looking.Unlock()
	return why
}

// secretive scans a readable text file in overlapping chunks and returns a reason if secrets are found.
func secretive(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return strs.Full(err.Error())
	}
	defer f.Close()
	piece := make([]byte, scanPiece)
	carried := 0
	for first := true; ; first = false {
		n, err := io.ReadFull(f, piece[carried:])
		window := piece[:carried+n]
		if first && !readable(window[:min(len(window), 512)]) {
			return ""
		}
		if keyed(window) {
			return "it appears to contain a private key, a token or a password."
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return ""
		case err != nil:
			return strs.Full(err.Error())
		}
		carried = min(len(window), scanOverlap)
		copy(piece, window[len(window)-carried:])
	}
}

// readable reports whether head looks like valid UTF-8 text without unexpected control characters.
func readable(head []byte) bool {
	if len(head) == 0 || bytes.ContainsFunc(head, func(r rune) bool { return r < ' ' && !strings.ContainsRune("\t\n\r\f", r) || r == 0x7f }) {
		return false
	}
	for cut := 0; cut < utf8.UTFMax && len(head) > 0 && !utf8.Valid(head); cut++ {
		head = head[:len(head)-1]
	}
	return len(head) > 0 && utf8.Valid(head)
}

// keyed reports whether text contains private key headers or patterns matched by redact.Holds.
func keyed(text []byte) bool {
	if bytes.Contains(text, []byte("PRIVATE KEY")) || bytes.Contains(text, []byte("PuTTY-User-Key-File")) {
		return true
	}
	return redact.Holds(string(text))
}
