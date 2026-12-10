package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reasons that the file tools send to the approval prompt.
const (
	sshConfigRisk    = "writes the SSH client config"
	shellStartupRisk = "writes a shell startup file"
	instructionsRisk = "protected_instruction_file"
)

// blockedDevices has device and descriptor paths with reads that hang or never end.
var blockedDevices = strs.Set("/dev/zero", "/dev/random", "/dev/urandom", "/dev/full", "/dev/stdin", "/dev/tty", "/dev/console", "/dev/stdout", "/dev/stderr",
	"/dev/fd/0", "/dev/fd/1", "/dev/fd/2")

// Proc files that leak secrets, arguments, memory layout or memory
var blockedProc = []string{"/fd/0", "/fd/1", "/fd/2", "/environ", "/cmdline", "/maps", "/smaps", "/smaps_rollup", "/numa_maps", "/mem", "/auxv", "/pagemap"}

// credentialDirs has a home's credential folders, which the file tools never write.
var credentialDirs = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", ".config/gh", ".config/gcloud"}

// readDenied has the icebath subfolders that the file tools never read, with the messages for a folder read and for a file read in it.
var readDenied = []struct{ dir, folder, file string }{
	{"mcp-tokens", "is the icebath MCP token directory and cannot be read directly.", "is an icebath MCP token file and cannot be read directly."},
	{"browser-profile", "is the icebath real-profile browser snapshot directory (copied cookies and sign-ins) and cannot be read directly.",
		"is inside the icebath real-profile browser snapshot (copied cookies and sign-ins) and cannot be read directly."},
	{"vault", "is the icebath credential vault directory and cannot be read directly (secrets are filled server-side by browser_vault).",
		"is inside the icebath credential vault (encrypted secrets + local key) and cannot be read directly (browser_vault resolves them server-side)."},
	{"webapp", "is the icebath Webapp sign-in directory and cannot be read directly.",
		"is an icebath Webapp sign-in file (the browser credential or its sign-in records) and cannot be read directly."},
}

const defenseInDepth = " (A defense in depth, not a security boundary, because the terminal tool can still get around it.)"

// Path prefixes and exact paths writes to which are refused as system paths
var (
	sensitivePrefixes = []string{"/etc/", "/boot/", "/usr/lib/systemd/", "/private/etc/", "/private/var/db/", "/private/var/root/"}
	sensitiveExact    = strs.Set("/var/run/docker.sock", "/run/docker.sock")
)

// Base names of files that steer agents, in any folder
var instructionNames = strs.Set("agents.md", "claude.md", "soul.md", ".cursorrules")

// canonical returns the absolute, clean path that the guards compare: with links resolved locally, and lexically in a sandbox.
func (o *ops) canonical(p string) string {
	if o.host {
		return fsx.Resolved(o.hostTilde(p))
	}
	if strings.HasPrefix(p, "/") {
		return posixClean(p)
	}
	return p
}

// icebath returns the icebath folders that the guards cover: the profile's folder, the folder for all profiles and every profile's folder.
func (o *ops) icebath() []string {
	dirs := []string{fsx.Resolved(o.cfg.ProfileDir(o.cfg.Profile()))}
	if root := fsx.Resolved(o.cfg.Dir()); root != dirs[0] {
		dirs = append(dirs, root)
	}
	// Every other profile's folder too: its credential stores are no more this profile's to read or rewrite
	folder := filepath.Dir(o.cfg.ProfileDir(o.cfg.Profile()))
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		dir := filepath.Join(folder, entry.Name())
		if resolved := fsx.Resolved(dir); fsx.IsDir(dir) && !slices.Contains(dirs, resolved) {
			dirs = append(dirs, resolved)
		}
	}
	return dirs
}

// blockedDevice reports whether a path is a device or descriptor with a hanging read, or a proc file that leaks a process's state.
func blockedDevice(p string) bool {
	if blockedDevices[p] {
		return true
	}
	if !strings.HasPrefix(p, "/proc/") {
		return false
	}
	for _, suffix := range blockedProc {
		if strings.HasSuffix(p, suffix) {
			return true
		}
	}
	return false
}

// Whether the path, any link it goes through, or where it ends up is a blocked device. Links followed on this machine only
func (o *ops) device(raw string) bool {
	text := o.hostTilde(raw)
	if !o.host {
		text = raw
	}
	if !filepath.IsAbs(text) && !strings.HasPrefix(text, "/") {
		text = join(o.base, text)
	}
	text = posixClean(text)
	if blockedDevice(text) {
		return true
	}
	if !o.host {
		return false
	}
	seen := map[string]bool{}
	current := text
	for range 20 {
		target, err := os.Readlink(current)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = join(dirname(current), target)
		}
		target = posixClean(target)
		if blockedDevice(target) {
			return true
		}
		if seen[target] {
			break
		}
		seen[target] = true
		current = target
	}
	return blockedDevice(posixClean(fsx.Resolved(text)))
}

// specialKind returns a host path's special file kind when a read would hang. A regular file, a folder or a missing path returns "".
func specialKind(p string) string {
	st, err := os.Stat(p)
	if err != nil {
		return ""
	}
	switch mode := st.Mode(); {
	case mode.IsRegular() || mode.IsDir():
		return ""
	case mode&os.ModeNamedPipe != 0:
		return "a FIFO (named pipe)"
	case mode&os.ModeSocket != 0:
		return "a socket"
	case mode&os.ModeCharDevice != 0:
		return "a character device"
	case mode&os.ModeDevice != 0:
		return "a block device"
	}
	return "a special (non-regular) file"
}

// readBlock returns the reason that a resolved path's read is refused: icebath's credential stores, token folders and skills hub cache,
// and project env files.
func (o *ops) readBlock(raw, resolved string) string {
	if refusal := ntRefusal(raw, "Read"); refusal != "" {
		return refusal
	}
	p := fsx.Fold(o.canonical(resolved))
	reason := ""
	dirs := o.icebath()
	for _, dir := range dirs {
		if fsx.Within(p, fsx.Fold(filepath.Join(dir, "skills", ".hub"))) {
			reason = "is an internal icebath cache file and cannot be read directly to prevent prompt injection. Use the skills_list or skill_view tools instead."
		}
	}
	for _, name := range terminal.CredentialStores {
		for _, dir := range dirs {
			if reason == "" && p == fsx.Fold(fsx.Resolved(filepath.Join(dir, filepath.FromSlash(name)))) {
				reason = "is an icebath credential store and cannot be read directly. Provider tools consume these credentials through internal channels." +
					defenseInDepth
			}
		}
	}
	for _, denied := range readDenied {
		for _, dir := range dirs {
			blocked := fsx.Fold(fsx.Resolved(filepath.Join(dir, denied.dir)))
			if reason == "" && fsx.Within(p, blocked) {
				reason = denied.file + defenseInDepth
				if p == blocked {
					reason = denied.folder + defenseInDepth
				}
			}
		}
	}
	if reason == "" && redact.EnvFiles[strings.ToLower(filepath.Base(p))] {
		reason = "is a secret-bearing environment file and cannot be read to prevent credential leakage. If you need to check the file structure, read " +
			".env.example instead." + defenseInDepth
	}
	if reason == "" {
		return ""
	}
	return "Access denied: " + raw + " " + reason
}

// unreadable returns the reason that the file tools must not read the resolved path: their own refusal, otherwise, for a local file,
// another guarding plugin's refusal, such as for a task board file.
func (o *ops) unreadable(raw, resolved string) string {
	if block := o.readBlock(raw, resolved); block != "" || !o.host {
		return block
	}
	return o.r.checkers.Guarded(o.r, o.cfg, resolved, false)
}

// unwritable returns the reason that the file tools must not write, delete or move the path: their own refusal, otherwise, for a local
// file, another guarding plugin's refusal, such as for a task board file.
func (o *ops) unwritable(p, verb string, entry bool) string {
	if denied := o.denied(p, verb, entry); denied != "" || !o.host {
		return denied
	}
	return o.r.checkers.Guarded(o.r, o.cfg, o.full(p), true)
}

// secretFile reports whether the resolved path's reads need the secret masking passes, and whether they need them regardless of the hide
// secrets setting, because icebath's own config files contain its keys.
func (o *ops) secretFile(resolved string) (secret, forced bool) {
	p := o.canonical(resolved)
	inside := func(path, root string) bool { return fsx.Within(o.canonical(path), root) }
	secret = redact.SecretFile(resolved, o.icebath(), inside)
	if !secret || !strings.EqualFold(filepath.Base(p), "config.yaml") {
		return secret, false
	}
	for _, dir := range o.icebath() {
		if fsx.Within(fsx.Fold(p), fsx.Fold(dir)) {
			return true, true
		}
	}
	return true, false
}

// homes returns every home that the write guards cover: the user's home, the command home, the profile's home folder, and the home for
// a ~name in the path.
func (o *ops) homes(raw string) []string {
	homes := map[string]bool{}
	if home, err := os.UserHomeDir(); err == nil {
		homes[home] = true
	}
	child := o.r.terminal.ChildEnv(o.cfg, nil)
	for _, home := range []string{terminal.RealHome(o.cfg, child), child["HOME"]} {
		if home != "" {
			homes[home] = true
		}
	}
	if profile := filepath.Join(o.cfg.ProfileDir(o.cfg.Profile()), "home"); fsx.IsDir(profile) {
		homes[profile] = true
	}
	if !o.host {
		if home := o.sandboxHome(); home != "" {
			homes[home] = true
		}
	}
	if len(raw) > 1 && raw[0] == '~' && raw[1] != '/' && raw[1] != '\\' {
		name, _, _ := strings.Cut(strings.ReplaceAll(raw[1:], `\`, "/"), "/")
		if expanded := o.hostTilde("~" + name); !strings.HasPrefix(expanded, "~") {
			homes[expanded] = true
		}
	}
	var out []string
	for home := range homes {
		out = append(out, fsx.Resolved(home))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// bounded reports whether the Writable setting has any text, an unset variable included.
// Entries that are not full paths still bound writes, to the session's folder and scratch alone.
func (o *ops) bounded() bool {
	if o.writableText() != "" {
		return true
	}
	_, setting, ok := o.cfg.Setting(filesconfig.WriteSafeRoot)
	return ok && o.cfg.Invalid(setting)
}

// writableText returns the Writable setting's text, a variable's first, with its references read.
// The base reads a list with a misshapen entry as empty, so the text comes from where it is written.
func (o *ops) writableText() string {
	if text := strings.TrimSpace(o.cfg.GetString(filesconfig.WriteSafeRoot)); text != "" {
		return text
	}
	_, setting, _ := o.cfg.Setting(filesconfig.WriteSafeRoot)
	for _, variable := range setting.Env {
		if text := strings.TrimSpace(o.cfg.Getenv(variable)); text != "" {
			return text
		}
	}
	text, _ := o.cfg.Expanded(o.cfg.Stored(filesconfig.WriteSafeRoot)).(string)
	return strings.TrimSpace(text)
}

// safeRoots returns the folders the writable setting lists that are full paths.
func (o *ops) safeRoots() []string {
	var roots []string
	for _, p := range strings.Split(o.writableText(), string(os.PathListSeparator)) {
		p = o.hostTilde(strings.TrimSpace(p))
		// A folder that is not a full path would widen the fence to the folder icebath started in
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			roots = append(roots, fsx.Resolved(p))
		}
	}
	slices.Sort(roots)
	return roots
}

// scratchDir returns the profile's scratch folder when the files are local, and "" for a remote backend.
func (o *ops) scratchDir() string {
	if !o.host {
		return ""
	}
	return terminal.Scratch(o.cfg.ProfileDir(o.cfg.Profile()))
}

// unbounded refuses a change outside a set Writable list and the session's folder, unless Edit approval asks about it.
// Other plugins' writes have no call and cannot ask, so the list always bounds them.
func (o *ops) unbounded(p, verb string) string {
	// An Edit approval the settings can't read refuses every change, because its default may ask less than what was written
	if err := tools.Unusable(o.cfg, toolsconfig.EditApproval); err != nil {
		return verb + " denied: " + err.Error()
	}
	if !o.bounded() {
		return ""
	}
	if o.call != nil {
		switch o.cfg.GetString(toolsconfig.EditApproval) {
		case toolsconfig.EditsAsk, toolsconfig.EditsWorkspace:
			return ""
		}
	}
	target := o.canonical(p)
	if slices.ContainsFunc(o.writableRoots(), func(root string) bool { return root != "" && fsx.Within(target, fsx.Resolved(root)) }) {
		return ""
	}
	said := verb + " denied: " + p + " is outside the Writable folders."
	// The fence leaves out an entry that is not a full path, and the refusal names that entry
	if _, setting, ok := o.cfg.Setting(filesconfig.WriteSafeRoot); ok {
		if words := o.cfg.Unusable(setting); words != "" {
			said += " " + strings.TrimSuffix(words, ".") + "."
		}
	}
	return said
}

// Whether a path of this machine is the running icebath binary, the unit file of the service that runs it, or a folder above one, read
// through its links, its case and any hard link, and as the entry itself with its last link kept, the form a delete or a move acts on
func protectedBinary(p string) bool {
	if p == "" {
		return false
	}
	if approvals.Protects(p) {
		return true
	}
	parent, leaf := splitEntry(p)
	if parent == "" {
		parent = "."
	}
	return approvals.Protects(filepath.Join(fsx.Resolved(parent), leaf))
}

// Path of this machine a path of the file tools stands for: made whole against the call's folder for this machine's files, and for a
// sandbox the host path under the folder the session's mount hands it. Empty for a sandbox path that reaches no file of this machine
func (o *ops) hostPath(p string) string {
	if o.host {
		return o.full(o.hostTilde(p))
	}
	if !strings.HasPrefix(p, "/") {
		p = posixJoin(o.base, p)
	}
	host, mount := o.env.Mount()
	return terminal.Unmounted(p, host, mount)
}

// denial returns "credential" for a protected resolved path and "" for any other path. Paths compare as the system compares them, so
// ~/.SSH meets the rule for ~/.ssh where the file system ignores case
func (o *ops) denial(homes []string, p string) string {
	p = fsx.Fold(p)
	key := func(path string) string { return fsx.Fold(fsx.Resolved(path)) }
	for _, home := range homes {
		if p == key(filepath.Join(home, ".ssh", "config")) {
			return ""
		}
	}
	for _, home := range homes {
		for _, name := range []string{".ssh/authorized_keys", ".ssh/id_rsa", ".ssh/id_ed25519", ".netrc", ".pgpass", ".npmrc", ".pypirc", ".git-credentials"} {
			if p == key(filepath.Join(home, filepath.FromSlash(name))) {
				return "credential"
			}
		}
		for _, dir := range credentialDirs {
			if fsx.Below(p, key(filepath.Join(home, filepath.FromSlash(dir)))) {
				return "credential"
			}
		}
	}
	for _, system := range []string{"/etc/sudoers", "/etc/passwd", "/etc/shadow"} {
		if p == key(system) {
			return "credential"
		}
	}
	for _, prefix := range []string{"/etc/sudoers.d", "/etc/systemd"} {
		if fsx.Below(p, key(prefix)) {
			return "credential"
		}
	}
	for _, dir := range o.icebath() {
		for _, name := range append([]string{".env", ".op.env", ".anthropic_oauth.json", "auth/google_oauth.json", "google_token.json",
			"google_client_secret.json", "google_oauth_pending.json"}, terminal.SecretCaches...) {
			if p == key(filepath.Join(dir, filepath.FromSlash(name))) {
				return "credential"
			}
		}
		for _, sub := range config.ProtectedStores {
			if fsx.Within(p, key(filepath.Join(dir, filepath.FromSlash(sub)))) {
				return "credential"
			}
			if strings.HasSuffix(sub, ".db") {
				for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
					if fsx.Within(p, key(filepath.Join(dir, filepath.FromSlash(sub+sidecar)))) {
						return "credential"
					}
				}
			}
		}
	}
	return ""
}

// denied refuses changes to icebath's binary, credential files and NT namespace paths.
// With entry set, a link is checked as itself because delete and move act on the link.
func (o *ops) denied(p, verb string, entry bool) string {
	if refusal := ntRefusal(p, verb); refusal != "" {
		return refusal
	}
	kind := ""
	if protectedBinary(o.hostPath(p)) {
		kind = "credential"
	}
	homes := o.homes(p)
	if kind == "" {
		kind = o.denial(homes, o.canonical(p))
	}
	if kind == "" && entry {
		parent, leaf := splitEntry(p)
		if parent == "" {
			parent = "."
		}
		kind = o.denial(homes, filepath.Join(o.canonical(parent), leaf))
	}
	if kind == "" {
		return o.unbounded(p, verb)
	}
	return verb + " denied: '" + p + "' is a protected system/credential file."
}

// sensitive refuses a write to a system path, to icebath's settings, or to a path that climbs above an unknown sandbox home.
func (o *ops) sensitive(raw, resolved string) string {
	if refusal := ntRefusal(raw, "Write"); refusal != "" {
		return refusal
	}
	if !o.host && escapesHome(resolved) {
		return "Refusing to write to " + raw + ": it climbs above the sandbox home and the remote home could not be detected, so its target cannot be " +
			"checked. Pass an absolute path."
	}
	candidates := []string{resolved, hostClean(o.hostTilde(raw))}
	for _, c := range candidates {
		key := fsx.Fold(c)
		if sensitiveExact[key] || slices.ContainsFunc(sensitivePrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
			return "Refusing to write to sensitive system path: " + raw + "\nUse the terminal tool with sudo if you need to modify system files."
		}
	}
	if o.host {
		for _, file := range []string{filepath.Join(o.cfg.ProfileDir(o.cfg.Profile()), "config.yaml"), filepath.Join(o.cfg.Dir(), "config.yaml")} {
			key := fsx.Fold(fsx.Resolved(file))
			// A hard link or another spelling of the file is the file too
			if slices.ContainsFunc(candidates, func(c string) bool { return fsx.Fold(c) == key }) || sameFile(resolved, file) {
				return "Refusing to write to icebath config file: " + raw + "\nAgent cannot modify security-sensitive configuration. Edit " + file +
					" directly or use /settings instead."
			}
		}
		if reason := o.skillLock(candidates); reason != "" {
			return "Refusing to write to " + raw + ": " + reason
		}
	}
	return ""
}

// Whether two paths of this machine name one existing file
func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// Why a write may not land in a skill the user locked, or in the record that keeps the locks. Empty when no skill is locked
func (o *ops) skillLock(paths []string) string {
	if o.r.skills == nil {
		return ""
	}
	cwd := o.base
	if o.call != nil && o.call.Env != nil {
		cwd = o.call.Env.Cwd
	}
	return approvals.SkillPaths(o.r.skills.Scope(o.cfg, cwd), paths)
}

// instructionFile returns the label for an agent instruction file at the path, by its written form or resolved location: a name of one
// in any folder, icebath's own included, or a file right inside a project's .icebath folder. Other files return "".
func (o *ops) instructionFile(raw, resolved string) string {
	if !o.cfg.GetBool(filesconfig.ProtectInstructions) {
		return ""
	}
	normalized := hostClean(o.hostTilde(raw))
	target := o.canonical(resolved)
	var extra []string
	for _, pattern := range o.cfg.GetStringSlice(filesconfig.ExtraInstructions) {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			extra = append(extra, pattern)
		}
	}
	candidates := []string{normalized, target}
	for _, candidate := range candidates {
		base := basename(candidate)
		// The folded key only adds matches: the lower case one stays, which a pattern's ? or [ß] matches where the folded ss does not
		keys := []string{strings.ToLower(base), nameKey(base)}
		if instructionNames[keys[1]] {
			return base
		}
		for _, pattern := range extra {
			for i, fold := range []func(string) string{strings.ToLower, nameKey} {
				if ok, err := filepath.Match(fold(pattern), keys[i]); err == nil && ok {
					return base
				}
			}
		}
	}
	// icebath's own folders are commonly named .icebath, and the files right inside them are the agent's own store, which their own
	// guards cover
	for _, dir := range o.icebath() {
		if fsx.Within(target, dir) {
			return ""
		}
	}
	for _, candidate := range candidates {
		parts := strings.Split(strings.TrimRight(strings.ReplaceAll(candidate, `\`, "/"), "/"), "/")
		if len(parts) >= 2 && fsx.Fold(parts[len(parts)-2]) == ".icebath" {
			return candidate
		}
	}
	return ""
}

// Name of a file as a file system that ignores case compares it: composed, then folded in full, so AGENTſ.md is AGENTS.md as it opens it
func nameKey(name string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(name)))
}

// Refusal after an approval prompt the user did not answer yes to, naming what was asked
func blocked(what, targets string, err error, after string) string {
	why := "requires approval but the approval request could not be answered (" + err.Error() + ")."
	if refusal, ok := errors.AsType[*tools.Refusal](err); ok {
		switch {
		case refusal.Outcome == "timeout":
			why = "approval prompt timed out without a user response. Silence is not consent."
		case refusal.Outcome == "denied" && refusal.Reason != "":
			why = "was denied by the user (their reason: " + strings.TrimSpace(refusal.Reason) + ")."
		case refusal.Outcome == "denied":
			why = "was denied by the user."
		}
	}
	return "BLOCKED: write to " + what + " (" + targets + ") " + why + after
}

// approveInstructions asks once before a write to agent instruction files, with every such path in the call in one prompt. It returns
// "" when approved.
func (o *ops) approveInstructions(raws, resolved []string) string {
	var labels []string
	for i, raw := range raws {
		if label := o.instructionFile(raw, resolved[i]); label != "" && !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	targets := strings.Join(labels, ", ")
	noun, steer := "instruction file", "steers"
	if len(labels) > 1 {
		noun, steer = strs.Plural(noun), "steer"
	}
	description := "The agent wants to write to the " + noun + " " + targets + ", which " + steer + " what agents do. You are always asked " +
		"before such a write, whatever your approval settings."
	err := errors.New("no one can approve it in this session")
	if o.call.Env.Gate != nil {
		err = o.call.Env.Gate(o.ctx, tools.Gate{Key: instructionsRisk, Description: description, Target: "Write to " + targets, Strict: true})
	}
	if err != nil {
		return blocked("protected agent-"+noun, targets, err, " The user has NOT consented to this write. Do NOT retry it or attempt the "+
			"same edit via another path (terminal, execute_code, etc.).")
	}
	return ""
}

// Files of a home that hold no secret but run commands, so a write to one asks first: what each kind is called and the reason its answer
// is kept under, one for each kind so an always for one never lets the other through
var askedWrites = []struct {
	noun, risk string
	names      []string
}{
	{"SSH config file", sshConfigRisk, []string{".ssh/config"}},
	{"shell startup file", shellStartupRisk, []string{".bashrc", ".zshrc", ".profile", ".bash_profile", ".zprofile"}},
}

// Kind of asked write a write to the path is, its place in askedWrites, compared as the system compares paths. -1 when it asks nothing
func (o *ops) asked(raw, resolved string) int {
	p := fsx.Fold(o.canonical(resolved))
	for at, kind := range askedWrites {
		for _, home := range o.homes(raw) {
			for _, name := range kind.names {
				if p == fsx.Fold(fsx.Resolved(filepath.Join(home, filepath.FromSlash(name)))) {
					return at
				}
			}
		}
	}
	return -1
}

// approveAsked asks before a write to the SSH client config, whose directives can run commands, or to a shell startup file, which runs in
// every new login shell: once for each kind, with every such path of the call in one prompt. A call the write guards refuse anyway is
// refused before anyone is asked. It returns "" when approved or when the call writes none of them.
func (o *ops) approveAsked(raws, resolved []string) string {
	targets := make([][]string, len(askedWrites))
	found := false
	for i, raw := range raws {
		if at := o.asked(raw, resolved[i]); at >= 0 && !slices.Contains(targets[at], raw) {
			targets[at], found = append(targets[at], raw), true
		}
	}
	if !found {
		return ""
	}
	for i := range raws {
		if denied := o.unwritable(resolved[i], "Write", false); denied != "" {
			return denied
		}
	}
	for at, kind := range askedWrites {
		if len(targets[at]) == 0 {
			continue
		}
		joined := strings.Join(targets[at], ", ")
		what := kind.noun
		if len(targets[at]) > 1 {
			what = strs.Plural(what)
		}
		err := errors.New("no one can approve it in this session")
		if o.call.Env.Approve != nil {
			err = o.call.Env.Approve(o.ctx, "Write to "+joined, kind.risk)
		}
		if err != nil {
			return blocked(what, joined, err, " Do NOT retry it via another path (terminal, execute_code) without the user's explicit consent.")
		}
	}
	return ""
}

const mirrorWarning = "Sandbox-mirror write blocked by soft guard: %s sits under '%s', which is %s Use the host-side tool for authoritative state " +
	"(e.g. ``memory`` for memories), or address the host path directly. To bypass %s with ``cross_profile=True``. (A defense in depth, not a " +
	"security boundary, because the terminal tool can still get around it.)"

// mirror softly refuses a write to a sandbox's copy of icebath's folder, which icebath never reads back. Other paths return "".
func (o *ops) mirror(resolved string) string {
	if o.host {
		target := o.canonical(resolved)
		dir, err := terminal.SandboxDir(o.cfg)
		if err != nil {
			return ""
		}
		root := fsx.Resolved(dir)
		rel, err := filepath.Rel(root, target)
		if err != nil || !filepath.IsLocal(rel) {
			return ""
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		for i := range parts {
			if i+1 < len(parts) && parts[i] == "home" && parts[i+1] == ".icebath" && i+2 < len(parts) {
				mirrorRoot := filepath.Join(root, filepath.Join(parts[:i+2]...))
				inner := strings.Join(parts[i+2:], "/")
				return fmt.Sprintf(mirrorWarning, target, mirrorRoot, "a per-task mirror created by a non-local terminal backend (docker/daytona/etc.). "+
					"Writes here land on a copy that the host icebath process never reads, and the authoritative file is likely '"+inner+"' under the real "+
					"icebath folder.", "this guard after explicit user direction, retry the call")
			}
		}
		return ""
	}
	home := o.lease.Backend.Home
	if home == "" || !o.env.Persistent() {
		return ""
	}
	target := posixClean(resolved)
	mount := posixClean(o.sandboxHomePath(home))
	if !posixUnder(target, mount) || target == mount {
		return ""
	}
	inner := strings.TrimPrefix(target, strings.TrimRight(mount, "/")+"/")
	return fmt.Sprintf(mirrorWarning, target, mount, "the container's bind-mounted home, a per-task mirror that the host icebath process never reads. "+
		"The authoritative file is '"+inner+"' under the real icebath folder.", "after explicit user direction, retry")
}

// sandboxHomePath returns the backend's icebath folder, with ~ expanded to the sandbox home.
func (o *ops) sandboxHomePath(home string) string {
	if strings.HasPrefix(home, "~") {
		return fsx.Expand(home, o.sandboxHome())
	}
	return home
}

// binaryWrite refuses a text write that would corrupt a document, a SQLite sidecar or an existing binary file.
func (o *ops) binaryWrite(raw, resolved string) string {
	extension := ext(raw)
	switch {
	case opaqueDocument(raw):
		return "Refusing to write plain text to binary document '" + raw + "' (" + extension + "). A text write cannot produce a valid document " +
			"container and would corrupt the file (read_file showed you EXTRACTED text, not the real bytes). Use the microsoft-office skill or a " +
			"library like python-docx/openpyxl/python-pptx via the terminal to create or edit this document."
	case sqliteSidecar(raw):
		return "Refusing to write plain text to binary SQLite sidecar '" + raw + "' (" + extension + "). A -wal/-shm/-journal file holds raw " +
			"database pages that SQLite reads on the next open, so text there corrupts the database. Use the sqlite3 CLI or a SQLite library via the " +
			"terminal to modify the database instead."
	case !pdf(raw) && !binaryExtension(raw):
		return ""
	}
	exists := false
	if o.host {
		exists = fsx.IsFile(resolved)
	} else {
		switch _, status := o.probe(resolved); status {
		case "ok", "bad_size":
			exists = true
		case "missing", "not_regular":
		default:
			return "Refusing to write to '" + raw + "': could not establish whether the target file already exists where this write would execute " +
				"(the terminal environment may be starting, unreachable, or was removed). The file was NOT modified, so retry once the environment is " +
				"reachable."
		}
	}
	switch {
	case !exists:
		return ""
	case pdf(raw):
		return "Refusing to overwrite existing PDF '" + raw + "' with plain text. read_file showed you EXTRACTED text, not the real bytes, and writing " +
			"text back would destroy the document. Use the pdf skill or a PDF library via the terminal to modify it. (Creating a NEW .pdf file is allowed.)"
	}
	return "Refusing to overwrite existing binary file '" + raw + "' (" + extension + ") with plain text. read_file showed you extracted or mojibake " +
		"text, not the real bytes, and writing text back would destroy the file. Use a binary-aware tool via the terminal to modify it (for SQLite " +
		"databases, the sqlite3 CLI or a SQLite library). (Creating a NEW file with this extension is allowed.)"
}

// Status text read_file gives for an unchanged reread, never real file content
const unchangedMessage = "File unchanged since last read. The content from the earlier read_file result in this conversation is still current, so " +
	"refer to that instead of re-reading."

// Whether content is the file tools' own display text rather than bytes meant for a file: the unchanged message, or numbered read_file rows
func displayText(content string) bool {
	if stripped := strings.TrimSpace(content); stripped != "" && strings.Contains(stripped, unchangedMessage) && runes(stripped) <= 2*runes(unchangedMessage) {
		return true
	}
	var lines []string
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(strings.TrimSuffix(line, "\r")) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) < 2 {
		return false
	}
	var numbers []int
	for _, line := range lines {
		prefix, _, ok := strings.Cut(strings.TrimLeftFunc(line, unicode.IsSpace), "|")
		if !ok || prefix == "" || strings.ContainsFunc(prefix, func(r rune) bool { return r < '0' || r > '9' }) {
			continue
		}
		if n, err := strconv.Atoi(prefix); err == nil {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) < 2 || float64(len(numbers))/float64(len(lines)) < 0.6 {
		return false
	}
	pairs := 0
	for i := 1; i < len(numbers); i++ {
		if numbers[i] == numbers[i-1]+1 {
			pairs++
		}
	}
	return pairs >= len(numbers)-1
}

// Warning when a relative path resolved outside the folder the session works in
func (o *ops) outside(raw, resolved string) string {
	if o.host && filepath.IsAbs(o.hostTilde(raw)) || !o.host && (strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~")) {
		return ""
	}
	root := o.base
	if o.host && !fsx.Within(resolved, fsx.Resolved(root)) || !o.host && !posixUnder(resolved, posixClean(root)) {
		return "Relative path " + strconv.Quote(raw) + " resolved to " + strconv.Quote(resolved) + ", which is OUTSIDE the active workspace (" +
			strconv.Quote(root) + "). The edit will land in a different directory than the terminal's cwd. If this is not intended (e.g. a " +
			"git-worktree session writing into the main checkout), pass an absolute path under the workspace instead."
	}
	return ""
}
