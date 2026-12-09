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

// Ends of the names of files an answer may name bare in its text to have them sent: images, sound, video, documents, data, maps, slides
// and archives
var sendable = strings.Fields("png jpg jpeg gif webp bmp tiff svg mp4 mov avi mkv webm 3gp mp3 m2a wav ogg opus m4a flac pdf docx doc " +
	"odt rtf txt md epub xlsx xls ods csv tsv json xml yaml yml kmz kml geojson gpx pptx ppt odp key zip tar gz tgz bz2 xz 7z rar apk ipa " +
	"html htm")

// Stores of icebath's shared folder and of a profile's folder that hold keys, sign-ins, settings or what sessions said, by path in the
// folder, beside the credential stores the file tools never read. The stores of a plugin are left to its own guard, which the tools ask
var keptBack = []string{"credentials", "config.yaml", "google_token.json", "google_oauth_pending.json", "pairing", "mcp-tokens", "webapp",
	"browser-profile", "vault", "proxy", "sessions", "sessions.db", "sessions.db-wal", "sessions.db-shm", "sessions.db-journal", "state.db",
	"state.db-wal", "state.db-shm", "state.db-journal"}

// Caches of the profile whose files go to a chat even with strict sending on, relative to its folder: those of media, and what generators
// make
var mediaCaches = []string{mediacache.Images, mediacache.Sounds, mediacache.Videos, mediacache.Documents, mediacache.Screenshots,
	generation.Generated}

// How much of a text file is looked through for keys at once, and how much of each piece the next one starts with, so a key where two
// meet is found
const (
	scanPiece   = 1 << 20
	scanOverlap = 8 << 10
)

// Files a route keeps of those its chat was sent, the newest. Files whose bytes the host keeps what it found in. And the largest file whose
// bytes are read for a digest to know it again by
const (
	sentKept   = 64
	lookedKept = 512
	digestMost = 64 << 20
)

// A file of this computer as a chat has it: where its links lead, its size, and its version (fsx.Settled), empty for a file changed a
// moment ago, as a change right after it may keep its version. A file of the media caches is named after what it holds and changes its
// time whenever the same bytes are kept again, so it goes by the start of the digest of its bytes its name carries instead, which also
// tells a copy the caches keep of another file. Given says the chat gave it, someone there having sent it, rather than having been sent it
type sentFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Given   bool   `json:"given,omitempty"`
}

// The file at the path as a chat of the profile of the settings is sent it, false when it is no file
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

// The start of the digest of the bytes of a file the media caches keep, which its name carries after the word for its kind, such as
// img_0123456789abcdef.png. Empty for a name that carries none
func hashed(name string) string {
	_, rest, ok := strings.Cut(name, "_")
	if !ok || len(rest) < 16 || strings.Trim(rest[:16], "0123456789abcdef") != "" {
		return ""
	}
	return rest[:16]
}

// The file as a chat is sent it with the start of the digest of its bytes, read off the file where its name does not carry it and it is
// no larger than a chat app takes
func digested(stamp sentFile) sentFile {
	if stamp.Digest != "" || stamp.Size > digestMost {
		return stamp
	}
	if whole, err := fsx.Digest(stamp.Path); err == nil && len(whole) >= 16 {
		stamp.Digest = whole[:16]
	}
	return stamp
}

// Whether the chat has the file as it is now: the file itself unchanged, or the same bytes in another file, such as a copy the media
// caches keep, which is read only where a file of the same size was sent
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

// The files of this computer among these as a chat has them, given by the chat or sent to it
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

// The files a reply names as a chat would have them, taken before any of their bytes are sent, by the path the reply named each by. Only
// a file settled then, or one of the media caches that goes by the digest its name carries, is taken, as one changed a moment ago may
// change again during the send without its version moving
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

// The files among those taken before the send that reached the chat, a file whose version moved since left out, as the chat may have any
// of its bytes
func (s sentFiles) reached(delivered []File) []sentFile {
	var out []sentFile
	for _, file := range delivered {
		if stamp, ok := s[file.Path]; ok && (stamp.Version == "" || fsx.Version(stamp.Path) == stamp.Version) {
			out = append(out, stamp)
		}
	}
	return out
}

// What the chat has with the files added, each once, the newest last and the oldest going past the most a route keeps. A file the chat
// gave stays one it gave when it is sent to it too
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

// The files the chat gave among those it has, which count whatever reply or session the chat goes on in
func given(had []sentFile) []sentFile {
	return slices.DeleteFunc(slices.Clone(had), func(kept sentFile) bool { return !kept.Given })
}

// Notes on every route of the chat the profile keeps that the chat has the files of this computer as these stamps have them: sent to it by
// the reply under way, or given by someone there. An answer there that names one of them bare goes without it while it is as it was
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A chat's file list could not be saved")
		}
	}
}

// Notes that the chat gave the files a user's message about to be answered carried, which an answer that names one bare never sends
// back
func (g *Gateway) answering(ctx context.Context, link *Link, r *route, files []File) {
	added := stamps(link.Config, files, true)
	if len(added) == 0 {
		return
	}
	r.mu.Lock()
	r.Files = joined(r.Files, added)
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Debug().Str("chat", r.chat().ID).Err(err).Msg("A chat's file list could not be saved")
	}
}

// Starts what the chat is known to have been sent again as a reply begins: the files earlier replies sent count no more, as the user may
// well have asked for one again, and those people there gave stay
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
		link.Log().Debug().Str("chat", r.chat().ID).Err(err).Msg("A chat's file list could not be saved")
	}
}

// The files of a reply among those posted, as the reply named them: files are those it sent, and named holds what the reply named for each
// of them, which is the file itself or what a voice message was made of
func reachedOf(posted, files, named []File) []File {
	var out []File
	for _, file := range posted {
		if i := slices.IndexFunc(files, func(one File) bool { return file.Path != "" && one.Path == file.Path }); i >= 0 && i < len(named) {
			out = append(out, named[i])
		}
	}
	return out
}

// What a file of a reply is called in the line that says the app would not take it, as code: the file of this computer the reply named,
// so the user can still find it once its path left the text, otherwise the name it goes by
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

// The answer with the files it names bare in its text, outside its code and its MEDIA: tags, as files for the chat: each path whose file
// goes is taken out of the text wherever the answer names it, and the file put after the text as a MEDIA: tag of the file of this computer.
// A path whose file is not there, may not be sent, or is one the chat has as it is now stays in the text, and nothing is said of it in the
// chat. Where the profile's commands run in a sandbox the paths are the sandbox's, and their files are had as fetched has those of a tag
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
	// The file of this computer each path stands for as the answer writes it, empty for one whose file does not go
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
		// A link whose words name a path taken out already loses its target alone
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

// What of an answer's text is taken out for a file that goes with it, from start up to end, and what takes its place
type cutout struct {
	start, end int
	with       string
}

// What is taken out of the text for a path from start up to end: the path, or, where it is the target of a link or an image of Markdown,
// such as [the chart](/tmp/chart.png), the whole of it, its words staying in its place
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

// The file of this computer a path an answer names bare stands for, where it goes: one that is there, that a MEDIA: tag naming it would
// send, and that the chat does not have as it is now. Empty for any other, with why written to the log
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
			Msg("A path in an answer stays as text because its file is not sent")
		return ""
	}
	if stamp, ok := stamped(cfg, host); ok && has(had, stamp) {
		link.Log().Info().Str("path", mention.Named).Msg("A path in an answer stays as text because the chat already has the file")
		return ""
	}
	return host
}

// A path as a MEDIA: tag names it: bare, or in quotes where it holds a space
func tagged(path string) string {
	if strings.ContainsAny(path, " \t") {
		return quoted(path)
	}
	return path
}

// Most bytes of a file sent on, each copied whole to be checked before it goes
const sendMost = 2 << 30

// Why a file of this computer may not be sent on from the profile of the settings, as a reply that names it is read: its place as
// placeBarred judges it, and its bytes as they are now, which the copy Unsendable makes is checked for again before anything goes
func (g *Gateway) barred(cfg *config.Config, path string) string {
	resolved := fsx.Resolved(path)
	if why := g.placeBarred(cfg, resolved); why != "" {
		return why
	}
	return g.inspected(resolved)
}

// The file of this computer as it goes on from the profile of the settings, to a chat or to a room its members share files in, and why it
// may not, empty when it may. Its links are resolved once, its place judged as placeBarred does, and its bytes copied into the profile's
// cache of files being sent and checked there for a private key or another credential, so what goes on is the copy, whose bytes are those
// checked, never the file again. The copy bears the name the file was named by, which a user is shown, and goes once every send of this
// process that holds it let it go. A file larger than a copy may be, or than the disk has room to copy, is refused. The runner host asks it
// for the features that send files on (runner.Runner.Unsendable)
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
		// A send that let go of the same copy between its making and its hold took it away, so it is made again
		if g.keepCopy(made.Path) {
			copied = made
			break
		}
		if try == 2 {
			return runner.Sendable{}, "its copy to be checked was taken away as it was made, so it is not sent."
		}
	}
	if why := secretive(copied.Path); why != "" {
		g.dropCopy(cfg, copied.Path, true)
		return runner.Sendable{}, why
	}
	return runner.Sent(copied.Path, name, copied.Size, func() { g.dropCopy(cfg, copied.Path, true) }), ""
}

// Holds the copy at the path for one more send of this process, false when it is no longer there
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

// Lets one send of this process go of the copy at the path, which goes once none holds it, unless kept for a later try of the same post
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

// The files a reply named as they go to the chat (sealFiles): each of this computer the copy of its bytes Unsendable made and checked, the
// copies by the path of the file named, which a later try of the same post takes up again, and why each file that does not go now is held
// back, by the path of the file named
type sealedFiles struct {
	files    []File
	copies   map[string]string
	withheld map[string]string
	held     []string
}

// The files a reply named as they go to the chat: the copy an earlier try of the same post made where it is still there, as it was checked
// as it was made, otherwise a copy Unsendable makes now. A file that may not go now keeps its place among them as a document, which goes
// alone in its message, so how far an earlier try got still counts the same messages, and is told in the chat in its place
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

// Lets go of the copies: each goes once no send of this process holds it, unless kept for a later try of the same post
func (g *Gateway) unseal(cfg *config.Config, sealed sealedFiles, keep bool) {
	for _, path := range sealed.held {
		g.dropCopy(cfg, path, !keep)
	}
}

// Why the place of a file of this computer keeps it from going on from the profile of the settings, to a chat or to a room its members
// share files in, beside what the tools' guards keep from being read. Empty when it may. Where its links lead decides. Never a file of the
// folder of another profile. Never one of the folders a system keeps for itself, of the folders of a home that hold keys and passwords, or
// of icebath's stores of keys, sign-ins, settings and sessions, unless a folder files go from lies inside that folder: a sendable folder, a
// media cache, a home or icebath's own. With strict sending on, only a file of the media caches or of a sendable folder, or one changed
// within the window where new files are trusted. What its bytes hold is checked apart (barred, Unsendable)
func (g *Gateway) placeBarred(cfg *config.Config, resolved string) string {
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "there is no such file."
	}
	if foreign(cfg, resolved) {
		return "it is in another profile's folder."
	}
	roots := sendableRoots(cfg)
	homes := homesOf(cfg)
	lifting := slices.Concat(roots, homes, []string{fsx.Resolved(cfg.Dir())})
	for _, denied := range deniedHere(cfg, homes) {
		if fsx.Within(resolved, denied) && !slices.ContainsFunc(lifting, func(root string) bool {
			return fsx.Within(resolved, root) && fsx.Within(root, denied)
		}) {
			return "files kept there are not sent anywhere."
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

// Whether a path, its links followed, lies in the folder of a profile other than the one of the settings: in the folder the profiles are
// kept in, or in the folder a profile's entry there leads to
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

// Folders of this computer whose files go to a chat even with strict sending on, links followed: the profile's media caches and the
// sendable folders of its settings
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

// homesOf returns the local home folders, with links resolved. Files in their key folders are never sent to a chat. The folders are the
// user's home, the home folder used by the profile's commands, and the profile's own home folder when it exists.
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

// deniedHere returns the paths, with links resolved, that are blocked as sources for files sent to a chat: system folders, the key and
// password folders in the homes, and the stores in icebath's shared folder and the profile's folder that contain keys, sign-ins, settings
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

// Why the bytes of the file at the path keep it from a chat, as secretive finds, kept for the file's version (fsx.Settled) so a file named
// again is not read again. A file changed a moment ago is read each time, as a change right after it may keep its version, and a key
// written into the file then must never pass on what was found of the file before it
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

// Why the bytes of the file at the path keep it from a chat: text that holds a private key, such as a key renamed to end in .pdf, or
// another credential the redaction knows by its shape, such as a token of a known kind or a password in an address or an assignment.
// Empty for any other file, and for one that holds no text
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

// Whether the first bytes of a file are text a user reads: no control characters but tabs, line ends and form feeds, and UTF-8 up to a
// character the end of what was read may cut in two
func readable(head []byte) bool {
	if len(head) == 0 || bytes.ContainsFunc(head, func(r rune) bool { return r < ' ' && !strings.ContainsRune("\t\n\r\f", r) || r == 0x7f }) {
		return false
	}
	for cut := 0; cut < utf8.UTFMax && len(head) > 0 && !utf8.Valid(head); cut++ {
		head = head[:len(head)-1]
	}
	return len(head) > 0 && utf8.Valid(head)
}

// Whether text holds a private key, of PEM or of PuTTY, or a credential the redaction masks whatever a profile says, such as a token of a
// known vendor or one a registrant added a pattern for
func keyed(text []byte) bool {
	if bytes.Contains(text, []byte("PRIVATE KEY")) || bytes.Contains(text, []byte("PuTTY-User-Key-File")) {
		return true
	}
	return redact.Holds(string(text))
}
