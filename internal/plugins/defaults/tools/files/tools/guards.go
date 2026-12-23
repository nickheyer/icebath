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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	filesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Approval prompt risk keys for protected file writes.
const (
	sshConfigRisk    = "writes the SSH client config"
	shellStartupRisk = "writes a shell startup file"
	instructionsRisk = "protected_instruction_file"
	autoRunRisk      = "writes an automatically executed file"
)

// Device and descriptor paths that block or never terminate on read.
var blockedDevices = []string{"/dev/zero", "/dev/random", "/dev/urandom", "/dev/full", "/dev/stdin", "/dev/tty", "/dev/console", "/dev/stdout",
	"/dev/stderr", "/dev/fd/0", "/dev/fd/1", "/dev/fd/2"}

// Procfs path suffixes that expose process secrets, arguments, or memory.
var blockedProc = []string{"/fd/0", "/fd/1", "/fd/2", "/environ", "/cmdline", "/maps", "/smaps", "/smaps_rollup", "/numa_maps", "/mem", "/auxv", "/pagemap"}

// Protected icebath subdirectories and their denial messages for directory and file reads.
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

// Sensitive system paths and prefixes blocked from writes.
var (
	sensitivePrefixes = []string{"/etc/", "/boot/", "/usr/lib/systemd/", "/private/etc/", "/private/var/db/", "/private/var/root/"}
	sensitiveExact    = []string{"/var/run/docker.sock", "/run/docker.sock"}
)

// Filenames of agent instruction files protected across all directories.
var instructionNames = []string{"agents.md", "claude.md", "soul.md", ".cursorrules"}

// canonical normalizes p for guard checks, resolving symlinks on host backends and cleaning paths lexically in sandboxes.
func (o *ops) canonical(p string) string {
	if o.host {
		return fsx.Resolved(o.hostTilde(p))
	}
	if pather, ok := o.env.(shellPather); ok {
		p = pather.ShellPath(p)
	}
	if strings.HasPrefix(p, "/") {
		return posixClean(p)
	}
	return p
}

// icebath returns all protected icebath root directories across the active profile and sibling profiles.
func (o *ops) icebath() []string {
	dirs := []string{fsx.Resolved(o.cfg.ProfileDir(o.cfg.Profile()))}
	if root := fsx.Resolved(o.cfg.Dir()); root != dirs[0] {
		dirs = append(dirs, root)
	}
	// Protect sibling profiles' directories so this profile cannot read or overwrite their credential stores.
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

// blockedDevice reports whether p is a blocking device path or a sensitive /proc entry.
func blockedDevice(p string) bool {
	if slices.Contains(blockedDevices, p) {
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

// device reports whether raw or any symlink target along its host resolution chain is a blocked device.
func (o *ops) device(raw string) bool {
	text := raw
	if o.host {
		text = o.hostTilde(raw)
	}
	if !filepath.IsAbs(text) && !strings.HasPrefix(text, "/") {
		text = o.joinPath(o.base, text)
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

// specialKind returns a description if p is a non-regular host file (FIFO, socket, device), or "" for regular files, directories, or missing paths.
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

// readBlock returns a denial message if raw or resolved targets protected icebath stores, caches, or secret env files.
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
	secrets := o.cfg.Secrets()
	if reason == "" && secrets.Held(p, nil, dirs) {
		reason = "is an icebath credential store and cannot be read directly. Provider tools consume these credentials through internal channels." +
			defenseInDepth
	}
	if homes := o.homes(raw); reason == "" && !o.sshConfig(homes, p) && secrets.Held(p, homes, nil) {
		reason = "holds the credentials of a command-line tool or another application and cannot be read directly." + defenseInDepth
	}
	if reason == "" && redact.EnvFile(filepath.Base(p)) {
		reason = "is a secret-bearing environment file and cannot be read to prevent credential leakage. If you need to check the file structure, read " +
			".env.example instead." + defenseInDepth
	}
	if reason == "" {
		return ""
	}
	return "Access denied: " + raw + " " + reason
}

// unreadable returns a denial message if reading resolved is blocked by file guards or another plugin's checker.
func (o *ops) unreadable(raw, resolved string) string {
	if block := o.readBlock(raw, resolved); block != "" || !o.host {
		return block
	}
	return o.r.checkers.Guarded(o.r, o.cfg, resolved, false)
}

// unwritable returns a denial message if modifying p is blocked by file guards or another plugin's checker.
func (o *ops) unwritable(p, verb string, entry bool) string {
	if denied := o.denied(p, verb, entry); denied != "" || !o.host {
		return denied
	}
	return o.r.checkers.Guarded(o.r, o.cfg, o.full(p), true)
}

// secretFile reports whether resolved requires secret redaction, and whether redaction is mandatory (e.g., icebath config.yaml).
func (o *ops) secretFile(resolved string) (secret, forced bool) {
	p := o.canonical(resolved)
	inside := func(path, root string) bool { return fsx.Within(o.canonical(path), root) }
	secret = redact.SecretFile(resolved, o.icebath(), inside) || o.cfg.Secrets().Marked(resolved)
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

// homes returns all resolved home directories covered by credential and startup-file write guards.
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
	// A ~user path names a host account only when the files are this computer's; a sandbox's accounts are never looked up here.
	if o.host && len(raw) > 1 && raw[0] == '~' && raw[1] != '/' && raw[1] != '\\' {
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

// bounded reports whether WriteSafeRoot is configured (including invalid or relative entries, which still restrict writes to workspace and scratch).
func (o *ops) bounded() bool {
	if o.writableText() != "" {
		return true
	}
	_, setting, ok := o.cfg.Setting(toolsconfig.WriteSafeRoot)
	return ok && o.cfg.Invalid(setting)
}

// writableText returns the raw WriteSafeRoot value, checking environment overrides before expanding the stored config string.
func (o *ops) writableText() string {
	if text := strings.TrimSpace(o.cfg.GetString(toolsconfig.WriteSafeRoot)); text != "" {
		return text
	}
	_, setting, _ := o.cfg.Setting(toolsconfig.WriteSafeRoot)
	for _, variable := range setting.Env {
		if text := strings.TrimSpace(o.cfg.Getenv(variable)); text != "" {
			return text
		}
	}
	text, _ := o.cfg.Expanded(o.cfg.Stored(toolsconfig.WriteSafeRoot)).(string)
	return strings.TrimSpace(text)
}

// safeRoots returns all resolved absolute directories configured in WriteSafeRoot.
func (o *ops) safeRoots() []string {
	var roots []string
	for _, p := range strings.Split(o.writableText(), string(os.PathListSeparator)) {
		p = o.hostTilde(strings.TrimSpace(p))
		// Ignore relative entries so they cannot widen the boundary to the process startup directory.
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			roots = append(roots, fsx.Resolved(p))
		}
	}
	slices.Sort(roots)
	return roots
}

// scratchDir returns the profile scratch directory on host backends, or "" for remote sandboxes.
func (o *ops) scratchDir() string {
	if !o.host {
		return ""
	}
	return terminal.Scratch(o.cfg.ProfileDir(o.cfg.Profile()))
}

// unbounded rejects writes outside writableRoots when WriteSafeRoot is set and interactive approval is not configured.
func (o *ops) unbounded(p, verb string) string {
	// Reject all writes if EditApproval is unreadable so a permissive default cannot bypass a stricter setting.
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
	// Surface any invalid WriteSafeRoot entry that was excluded from writable roots.
	if _, setting, ok := o.cfg.Setting(toolsconfig.WriteSafeRoot); ok {
		if words := o.cfg.Unusable(setting); words != "" {
			said += " " + strings.TrimSuffix(words, ".") + "."
		}
	}
	return said
}

// protectedBinary reports whether host path p refers to the running icebath binary, its service unit, or a parent directory.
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

// hostPath maps a tool path to its host filesystem path, or "" if a sandbox path is not mounted from the host.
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

// sshConfig reports whether p, folded, is the SSH client configuration of one of homes. It holds no key and editing it is routine, so it is
// not refused as a credential: writing it asks for approval instead.
func (o *ops) sshConfig(homes []string, p string) bool {
	p = fsx.Fold(p)
	return slices.ContainsFunc(homes, func(home string) bool { return p == fsx.Fold(fsx.Resolved(filepath.Join(home, ".ssh", "config"))) })
}

// denial returns "credential" if resolved path p is a credential location of homes or of icebath's folders, a session store, or a
// system account file, using platform case folding.
func (o *ops) denial(homes []string, p string) string {
	p = fsx.Fold(p)
	key := func(path string) string { return fsx.Fold(fsx.Resolved(path)) }
	if o.sshConfig(homes, p) {
		return ""
	}
	dirs := o.icebath()
	if o.cfg.Secrets().Held(p, homes, dirs) {
		return "credential"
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
	for _, dir := range dirs {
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

// denied checks whether modifying p is forbidden (NT namespaces, binaries, credentials, or outside writable roots); entry checks symlink parents.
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
		entryPath := p
		if !o.host {
			if pather, ok := o.env.(shellPather); ok {
				entryPath = pather.ShellPath(entryPath)
			}
		}
		parent, leaf := splitEntry(entryPath)
		if parent == "" {
			parent = "."
		}
		joined := filepath.Join(o.canonical(parent), leaf)
		if !o.host {
			joined = posixJoin(strings.TrimSuffix(o.canonical(parent), "/")+"/", leaf)
		}
		kind = o.denial(homes, joined)
	}
	if kind == "" {
		return o.unbounded(p, verb)
	}
	return verb + " denied: '" + p + "' is a protected system/credential file."
}

// sensitive blocks writes to system paths, icebath config files, locked skills, or unresolvable sandbox home traversals.
func (o *ops) sensitive(raw, resolved string) string {
	if refusal := ntRefusal(raw, "Write"); refusal != "" {
		return refusal
	}
	if !o.host && escapesHome(resolved) {
		return "Refusing to write to " + raw + ": it climbs above the sandbox home and the remote home could not be detected, so its target cannot be " +
			"checked. Pass an absolute path."
	}
	candidates := []string{resolved, o.lexical(raw)}
	for _, c := range candidates {
		key := fsx.Fold(c)
		if slices.Contains(sensitiveExact, key) || slices.ContainsFunc(sensitivePrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
			return "Refusing to write to sensitive system path: " + raw + "\nUse the terminal tool with sudo if you need to modify system files."
		}
	}
	if o.host {
		configFiles := []string{filepath.Join(o.cfg.ProfileDir(o.cfg.Profile()), "config.yaml"), filepath.Join(o.cfg.Dir(), "config.yaml")}
		for _, dir := range o.icebath() {
			if f := filepath.Join(dir, "config.yaml"); !slices.Contains(configFiles, f) {
				configFiles = append(configFiles, f)
			}
		}
		for _, file := range configFiles {
			key := fsx.Fold(fsx.Resolved(file))
			// Match by path normalization and inode identity to catch hard links.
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

// sameFile reports whether two host paths refer to the same underlying file.
func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// skillLock returns a denial reason if any path targets a locked skill or lock record.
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

// instructionFile returns a display label if raw or resolved is a protected agent instruction file or inside a project .icebath directory.
func (o *ops) instructionFile(raw, resolved string) string {
	if !o.cfg.GetBool(filesconfig.ProtectInstructions) {
		return ""
	}
	normalized := o.lexical(raw)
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
		// Check both strings.ToLower and full Unicode case folding so glob wildcards like ? or [ß] still match.
		keys := []string{strings.ToLower(base), nameKey(base)}
		if slices.Contains(instructionNames, keys[1]) {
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
	// Skip icebath's own profile directories, which have dedicated credential and config guards.
	for _, dir := range o.icebath() {
		if fsx.Within(target, dir) {
			return ""
		}
	}
	for _, candidate := range candidates {
		parts := strings.Split(strings.TrimRight(strings.ReplaceAll(candidate, `\`, "/"), "/"), "/")
		if len(parts) >= 2 && (fsx.Fold(parts[len(parts)-2]) == ".icebath" ||
			fsx.Fold(parts[len(parts)-2]) == ".github" && nameKey(parts[len(parts)-1]) == "copilot-instructions.md") {
			return candidate
		}
	}
	return ""
}

// nameKey normalizes a filename to NFC and applies full Unicode case folding.
func nameKey(name string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(name)))
}

// blocked formats a denial message when a write approval prompt is denied, timed out, or unavailable.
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

// approveInstructions prompts once for all protected agent instruction files in a call, returning "" if approved.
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
	err := errors.New("no approval handler is available in this session")
	if o.call.Env.Gate != nil {
		err = o.call.Env.Gate(o.ctx, tools.Gate{Key: instructionsRisk, Description: description, Target: "Write to " + targets, Strict: true})
	}
	if err != nil {
		return blocked("protected agent-"+noun, targets, err, " The user has NOT consented to this write. Do NOT retry it or attempt the "+
			"same edit via another path (terminal, execute_code, etc.).")
	}
	return ""
}

// Files that execute commands automatically rather than store secrets, each with its own approval risk key.
var askedWrites = []struct {
	noun, risk string
	names      []string
}{
	{"SSH config file", sshConfigRisk, []string{".ssh/config"}},
	{"shell startup file", shellStartupRisk, []string{".bashrc", ".zshrc", ".profile", ".bash_profile", ".zprofile", ".zshenv", ".zlogin", ".bash_login"}},
	{"automatically executed file", autoRunRisk, nil},
}

// asked returns the askedWrites index matching raw or resolved, or -1 if no interactive approval category applies.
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
	if o.actsLaterPath(raw, resolved) != "" {
		return 2
	}
	return -1
}

// approveAsked prompts once per category for SSH config or shell startup file writes after running standard write guards.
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
		err := errors.New("no approval handler is available in this session")
		if o.call.Env.Approve != nil {
			err = o.call.Env.Approve(o.ctx, "Write to "+joined, kind.risk)
		}
		if err != nil {
			return blocked(what, joined, err, " Do NOT retry it via another path (terminal, execute_code) without the user's explicit consent.")
		}
	}
	return ""
}

const mirrorWarning = "Sandbox-mirror write blocked by soft guard: %s is under '%s', which is %s Use the host-side tool for authoritative state " +
	"(e.g. ``memory`` for memories), or address the host path directly. To bypass %s with ``cross_profile=True``. (A defense in depth, not a " +
	"security boundary, because the terminal tool can still get around it.)"

// mirror blocks writes to a sandbox mirror of the icebath directory unless bypassed.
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
	declared := o.lease.Backend.Home
	if declared == "" || !o.env.Persistent() {
		return ""
	}
	target := posixClean(resolved)
	home := o.sandboxHome()
	mount, inside := terminal.Located(declared, home, target)
	if !inside || target == mount {
		return ""
	}
	if mount == "" {
		mount = declared
	}
	own, mine := terminal.Located(o.lease.Backend.ProfileHome(o.cfg), home, target)
	switch {
	case !mine:
		return fmt.Sprintf(mirrorWarning, target, mount, "where the sandbox mirrors each profile's icebath folder. This path belongs to another "+
			"profile, which this profile never reads or syncs.", "this guard after explicit user direction, retry")
	case target == own:
		return ""
	case own == "":
		return fmt.Sprintf(mirrorWarning, target, mount, "the sandbox mirror of this profile's icebath folder. Writes here only modify the mirror, "+
			"not the host icebath files. The authoritative file is at the same path under the real icebath folder.",
			"this guard after explicit user direction, retry")
	}
	inner := strings.TrimPrefix(target, own+"/")
	return fmt.Sprintf(mirrorWarning, target, own, "the sandbox mirror of this profile's icebath folder. Writes here only modify the mirror, "+
		"not the host icebath files. The authoritative file is '"+inner+"' under the real icebath folder.",
		"this guard after explicit user direction, retry")
}

// binaryWrite blocks plain-text writes to container documents, SQLite sidecars, or existing binary files.
func (o *ops) binaryWrite(raw, resolved string) string {
	check := raw
	if !o.host {
		if pather, ok := o.env.(shellPather); ok {
			check = pather.ShellPath(raw)
		}
	}
	extension := ext(check)
	switch {
	case opaqueDocument(check):
		return "Refusing to write plain text to binary document '" + raw + "' (" + extension + "). A text write cannot produce a valid document " +
			"container and would corrupt the file (read_file showed you EXTRACTED text, not the real bytes). Use the microsoft-office skill or a " +
			"library like python-docx/openpyxl/python-pptx via the terminal to create or edit this document."
	case sqliteSidecar(check):
		return "Refusing to write plain text to binary SQLite sidecar '" + raw + "' (" + extension + "). A -wal/-shm/-journal file contains raw " +
			"database pages that SQLite reads on the next open, so text there corrupts the database. Use the sqlite3 CLI or a SQLite library via the " +
			"terminal to modify the database instead."
	case !pdf(check) && !binaryExtension(check):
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
	case pdf(check):
		return "Refusing to overwrite existing PDF '" + raw + "' with plain text. read_file showed you EXTRACTED text, not the real bytes, and writing " +
			"text back would destroy the document. Use the pdf skill or a PDF library via the terminal to modify it. (Creating a NEW .pdf file is allowed.)"
	}
	return "Refusing to overwrite existing binary file '" + raw + "' (" + extension + ") with plain text. read_file showed you extracted or mojibake " +
		"text, not the real bytes, and writing text back would destroy the file. Use a binary-aware tool via the terminal to modify it (for SQLite " +
		"databases, the sqlite3 CLI or a SQLite library). (Creating a NEW file with this extension is allowed.)"
}

// unchangedMessage is returned by read_file when a file region has not changed since the last read.
const unchangedMessage = "File unchanged since last read. The content from the earlier read_file result in this conversation is still current, so " +
	"refer to that instead of re-reading."

// displayText reports whether content looks like read_file output (unchangedMessage or line-numbered rows) rather than raw file text.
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

// outside returns a warning if a relative path resolved outside the active workspace directory.
func (o *ops) outside(raw, resolved string) string {
	// A shell that takes paths in its own form is the user's own computer: a path there resolves against that computer's own folder,
	// its only workspace, so nothing lands in a different checkout of this machine.
	if _, ok := o.env.(shellPather); ok && !o.host {
		return ""
	}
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
