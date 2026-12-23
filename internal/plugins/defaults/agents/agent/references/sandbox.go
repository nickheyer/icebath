package references

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Sandboxed profiles (containers, remote machines, or extension terminals) keep files where commands run, so references
// read from the same location the agent uses:
//
//   - files inside a locally mounted session folder are read directly from the host,
//   - all other files are fetched from the sandbox, and git runs inside the sandbox.
//
// The sandbox starts on demand when expanding a reference if it is not yet running.

// fetchMost caps sandbox file fetches for references, leaving headroom for inline text and extracted documents.
const fetchMost = 64 << 20

// sandboxed reports whether cfg's commands run somewhere other than among this computer's own files, and the backend's title.
func (b *builtin) sandboxed(ask references.Ask) (string, bool) {
	if b.terminal == nil || ask.Config == nil {
		return "", false
	}
	backend, err := b.terminal.Configured(ask.Config)
	if err != nil {
		return "", false
	}
	return strs.Filled(backend.Title, backend.Name), backend.Remote || backend.Container || b.terminal.Sandboxed(ask.Config)
}

// placed resolves whether a referenced path should be read locally (here) or inside the session's sandbox (there).
// Exactly one return value is non-empty. Relative paths staying within the mounted host folder, host paths inside that mount,
// and sandbox paths mapping back to that mount resolve locally. All other paths on sandboxed profiles resolve in the sandbox,
// with ~ representing the sandbox home folder.
func (b *builtin) placed(ask references.Ask, target string) (here, there string) {
	named := strings.TrimSpace(target)
	if _, boxed := b.sandboxed(ask); !boxed || named == "" {
		return named, ""
	}
	host, mount := b.terminal.Shared(ask.Config, ask.Folder)
	switch {
	case named == "~" || strings.HasPrefix(named, "~/"):
		return "", named
	case !filepath.IsAbs(named) && !strings.HasPrefix(named, "/"):
		if host != "" && ask.Folder != "" {
			if joined := filepath.Join(ask.Folder, named); fsx.Within(joined, host) {
				return joined, ""
			}
		}
		return "", filepath.ToSlash(named)
	case host != "" && fsx.Within(filepath.Clean(named), host):
		return named, ""
	case host != "":
		if unmounted := terminal.Unmounted(named, host, mount); unmounted != "" {
			return unmounted, ""
		}
	}
	return "", path.Clean(filepath.ToSlash(named))
}

// leased returns the session's sandbox, started when it is not running, and the folder its commands start in.
func (b *builtin) leased(ctx context.Context, ask references.Ask) (*terminal.Lease, string, error) {
	title, _ := b.sandboxed(ask)
	if ask.Session == "" {
		return nil, "", fmt.Errorf("This reference reads a session's %s sandbox, but this message is not part of a session.", title)
	}
	lease, err := b.terminal.Acquire(ctx, ask.Config, ask.Session, ask.Folder)
	if err != nil {
		return nil, "", fmt.Errorf("The %s sandbox could not be reached: %s", title, strs.Lower(strs.Full(terminal.RedactError(err.Error()))))
	}
	if lease.Env == nil {
		lease.Release()
		return nil, "", fmt.Errorf("The %s sandbox is not running.", title)
	}
	return lease, lease.Folder(""), nil
}

// fetched copies sandbox file at to a local temp file and returns the local path, canonical sandbox path, and release callback.
// Chat users are limited to the session's working folder. Sandbox login scripts and credential files are never attached.
func (b *builtin) fetched(ctx context.Context, ask references.Ask, at string) (copied, shown string, release func(), err error) {
	title, _ := b.sandboxed(ask)
	lease, folder, err := b.leased(ctx, ask)
	if err != nil {
		return "", "", nil, err
	}
	home := strings.TrimSuffix(lease.Env.SandboxHome(), "/")
	switch {
	case at == "~" || strings.HasPrefix(at, "~/"):
		if home == "" {
			lease.Release()
			return "", "", nil, fmt.Errorf("The %s sandbox home folder is unknown. Specify an absolute path starting with /.", title)
		}
		at = home + at[1:]
	case !strings.HasPrefix(at, "/"):
		at = path.Join(folder, at)
	}
	at = path.Clean(at)
	refuse := func(why string) (string, string, func(), error) {
		lease.Release()
		return "", "", nil, errors.New(why)
	}
	if ask.Chat && at != folder && !strings.HasPrefix(at, strings.TrimSuffix(folder, "/")+"/") {
		return refuse("Path lies outside the session directory (" + folder + "), and chat users can only attach files from the session " +
			"directory or their chat.")
	}
	if home != "" && path.Dir(at) == home && slices.Contains(startupFiles, path.Base(at)) {
		return refuse("File in the sandbox's home directory contains login scripts and cannot be attached.")
	}
	copied, unsent := b.terminal.Fetched(ctx, ask.Config, func() *terminal.Lease { return lease }, at, false, fetchMost)
	if unsent != nil {
		switch unsent.Kind {
		case terminal.UnsentMissing:
			return refuse("File not found in the " + title + " sandbox: " + at + ".")
		case terminal.UnsentKept:
			return refuse("File or folder in the sandbox contains keys or credentials and cannot be attached.")
		case terminal.UnsentStopped:
			return refuse("The " + title + " sandbox is not running.")
		}
		return refuse(at + " could not be read from the " + title + " sandbox: " +
			strs.Lower(strs.Full(strs.Filled(unsent.Reason, "the sandbox did not return a reason"))))
	}
	return copied, at, lease.Release, nil
}

// located returns the local path to read for target, the corresponding sandbox path (empty for local files), and a cleanup callback.
func (b *builtin) located(ctx context.Context, ask references.Ask, target string) (path, shown string, release func(), err error) {
	here, there := b.placed(ask, target)
	if there != "" {
		return b.fetched(ctx, ask, there)
	}
	path, err = b.resolve(ctx, ask, here)
	return path, "", func() {}, err
}

// ran runs a command in the session's sandbox folder and returns what it printed, at most most characters.
func (b *builtin) ran(ctx context.Context, ask references.Ask, folder, command string, most int) (string, bool, error) {
	lease, start, err := b.leased(ctx, ask)
	if err != nil {
		return "", false, err
	}
	defer lease.Release()
	result, err := lease.Env.Execute(ctx, command, terminal.Exec{Cwd: strs.Filled(folder, start), Timeout: gitTimeout, Limit: most, Raw: true,
		Profile: ask.Config.Profile()})
	switch {
	case err != nil:
		return "", false, errors.New(strs.Full(terminal.RedactError(err.Error())))
	case result.TimedOut:
		return "", false, fmt.Errorf("did not finish within %s.", strs.Span(gitTimeout))
	case result.Code != 0:
		return "", false, errors.New(strs.Full(strings.TrimSpace(strs.Filled(result.Output, "the command exited with no output"))))
	}
	return result.Output, result.Total > most, nil
}

// boxedRepository reports whether the session's git repository lives inside the sandbox rather than a locally mounted host folder.
func (b *builtin) boxedRepository(ask references.Ask) bool {
	if _, boxed := b.sandboxed(ask); !boxed {
		return false
	}
	host, _ := b.terminal.Shared(ask.Config, ask.Folder)
	return host == "" || ask.Folder == "" || !fsx.Within(ask.Folder, host)
}

// boxedFiles lists up to most files under sandbox folder at using forward-slash relative paths (tracked/untracked git files,
// or all non-.git files outside a repository).
func (b *builtin) boxedFiles(ctx context.Context, ask references.Ask, at string, most int) ([]string, error) {
	// Skip lines starting with a double quote (filenames git had to quote).
	command := "{ git -c core.quotePath=false ls-files --cached --others --exclude-standard -- . 2>/dev/null || " +
		"find . -type f -not -path './.git/*'; } | head -c 8388608"
	out, _, err := b.ran(ctx, ask, at, command, 8<<20)
	if err != nil {
		return nil, err
	}
	var files []string
	seen := map[string]bool{}
	for _, name := range strings.Split(out, "\n") {
		name = strings.TrimPrefix(strings.TrimRight(name, "\r"), "./")
		if name == "" || strings.HasPrefix(name, `"`) || seen[name] {
			continue
		}
		seen[name] = true
		if files = append(files, name); len(files) >= most {
			break
		}
	}
	return files, nil
}

// holdsSecrets reports whether a local file reference must always be redacted regardless of profile settings (profile or
// global secret stores, or explicitly marked secret files). Sandbox files skip credential locations via terminal.Withheld
// and follow normal redaction settings.
func (b *builtin) holdsSecrets(ask references.Ask, ref references.Reference) bool {
	here, there := b.placed(ask, ref.Target)
	if there != "" || here == "" || ask.Config == nil {
		return false
	}
	named := fsx.ExpandHome(here)
	if !filepath.IsAbs(named) {
		if ask.Folder == "" {
			return false
		}
		named = filepath.Join(ask.Folder, named)
	}
	resolved := fsx.Resolved(named)
	dirs := []string{fsx.Resolved(ask.Config.ProfileDir(ask.Config.Profile())), fsx.Resolved(ask.Config.Dir())}
	return redact.SecretFile(resolved, dirs, fsx.Within) || ask.Config.Secrets().Marked(resolved)
}

// boxedProject returns cached sandbox project files for tab completion, kept for listingKept. It never starts a stopped sandbox.
func (b *builtin) boxedProject(ctx context.Context, ask references.Ask) []string {
	if ask.Session == "" {
		return nil
	}
	key := "sandbox\x00" + ask.Config.Profile() + "\x00" + ask.Session
	b.mu.Lock()
	kept, ok := b.listed[key]
	b.mu.Unlock()
	if ok && time.Since(kept.at) < listingKept {
		return kept.files
	}
	held := b.terminal.Held(ask.Config, ask.Session, ask.Folder)
	if held == nil {
		return nil
	}
	running := held.Env != nil
	held.Release()
	if !running {
		return nil
	}
	files, err := b.boxedFiles(ctx, ask, "", scanned)
	if err != nil {
		files = nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, old := range b.listed {
		if time.Since(old.at) >= listingKept {
			delete(b.listed, name)
		}
	}
	b.listed[key] = listing{files: files, at: time.Now()}
	return files
}

// boxedEntries returns one-level completion offers for sandbox files or folders under the working directory matching typed.
func (b *builtin) boxedEntries(ctx context.Context, ask references.Ask, prefix, typed string, limit int, folders bool) []references.Offer {
	if limit <= 0 {
		return nil
	}
	typed = strings.TrimLeft(typed, "`\"'")
	dir, part := path.Split(filepath.ToSlash(typed))
	lower := strings.ToLower(part)
	seen := map[string]bool{}
	var names, dirs []string
	for _, file := range b.boxedProject(ctx, ask) {
		rest, ok := strings.CutPrefix(file, dir)
		if !ok || rest == "" {
			continue
		}
		name, below, deeper := strings.Cut(rest, "/")
		if !strings.HasPrefix(strings.ToLower(name), lower) || part == "" && strings.HasPrefix(name, ".") || seen[name] {
			continue
		}
		seen[name] = true
		switch {
		case deeper && below != "":
			dirs = append(dirs, name)
		case !folders:
			names = append(names, name)
		}
	}
	slices.Sort(dirs)
	slices.Sort(names)
	var out []references.Offer
	for _, name := range dirs {
		out = append(out, references.Offer{Text: references.Written("@"+prefix+":", dir+name+"/"), Display: name + "/", Meta: "folder"})
	}
	for _, name := range names {
		out = append(out, references.Offer{Text: references.Written("@"+prefix+":", dir+name), Display: name, Meta: "in the sandbox"})
	}
	return out[:min(len(out), limit)]
}
