package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Remote workspace settings.
const (
	// shellTimeout bounds one remote operation.
	shellTimeout = 60 * time.Second
	// probeTimeout bounds the rename support probe.
	probeTimeout = 5 * time.Second
	// Markers the remote scripts print around their answers.
	markError = "__ICEBATH_FS_ERROR__:"
	markSize  = "__ICEBATH_FS_SIZE__:"
	markPath  = "__ICEBATH_FS_PATH__:"
	markMeta  = "__ICEBATH_FS_META__:"
)

// shellPlace serves a workspace through its terminal environment with POSIX shell scripts, so it works over SSH, in a container or in
// any other sandbox the terminal reaches. File contents travel base64 encoded, so binary files survive the text channel.
type shellPlace struct {
	env terminal.Environment
	// dir is the workspace folder and user the workspace user's home folder.
	dir, user string
	// facts remembers whether rename works in this environment.
	facts *facts
}

func (s *shellPlace) folder() string { return s.dir }
func (s *shellPlace) home() string   { return s.user }
func (s *shellPlace) local() bool    { return false }

// quote returns word as one single-quoted shell word.
func quote(word string) string { return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'" }

// run executes script in the environment, outside any folder that may be gone.
func (s *shellPlace) run(ctx context.Context, script string, stdin *string, timeout time.Duration) (*terminal.Result, error) {
	result, err := s.env.Execute(ctx, script, terminal.Exec{Cwd: "/", Timeout: timeout, Stdin: stdin, Raw: true})
	if err != nil {
		return nil, failure(codeBroken, "The workspace machine could not be reached. "+strs.Full(err.Error()))
	}
	if result.TimedOut {
		return nil, failure(codeBroken, "The workspace machine took too long to answer. Try again.")
	}
	return result, nil
}

// errorIn returns the failure a script reported in output, or fallback's.
func errorIn(output, fallback string) error {
	for _, line := range strings.Split(output, "\n") {
		if code, ok := strings.CutPrefix(strings.TrimSpace(line), markError); ok {
			switch code = strings.TrimSpace(code); code {
			case "ETOOMANY":
				return failure(codeInvalid, "The folder holds more than 10,000 entries, too many to rename here.")
			case "ELINKED":
				return failure(codeInvalid, "A folder above the path is a link, so it cannot be renamed here.")
			case "EFS_UNSUPPORTED":
				return failure(codeUnsupported, "The workspace file system cannot rename that.")
			case "":
				return failure(fallback, "")
			default:
				return failure(code, "")
			}
		}
	}
	return failure(fallback, "")
}

// marked returns the value after the first line starting with mark.
func marked(output, mark string) (string, bool) {
	for _, line := range strings.Split(output, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), mark); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func (s *shellPlace) normalize(raw string) (string, error) {
	raw, err := rawPath(raw)
	if err != nil {
		return "", err
	}
	switch {
	case raw == "~":
		raw = s.user
	case strings.HasPrefix(raw, "~/"):
		raw = path.Join(s.user, raw[2:])
	case !strings.HasPrefix(raw, "/"):
		raw = path.Join(s.dir, raw)
	}
	if !strings.HasPrefix(raw, "/") {
		return "", failure(codeInvalid, "")
	}
	return steady(raw, path.Clean), nil
}

func (s *shellPlace) list(ctx context.Context, dir string) ([]entry, error) {
	script := `p=` + quote(dir) + `
if [ ! -e "$p" ] && [ ! -L "$p" ]; then printf '` + markError + `ENOENT\n'; exit 44; fi
if [ ! -d "$p" ]; then printf '` + markError + `ENOTDIR\n'; exit 45; fi
if [ ! -r "$p" ]; then printf '` + markError + `EACCES\n'; exit 46; fi
for child in "$p"/* "$p"/.[!.]* "$p"/..?*; do
  [ -e "$child" ] || [ -L "$child" ] || continue
  name=${child##*/}
  if [ -d "$child" ]; then kind=d; else kind=f; fi
  printf '%s\t%s\t%s\n' "$(printf '%s' "$name" | base64 | tr -d '\r\n')" "$(printf '%s' "$child" | base64 | tr -d '\r\n')" "$kind"
done`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil {
		return nil, err
	}
	if result.Code != 0 {
		return nil, errorIn(result.Output, codeBroken)
	}
	var out []entry
	for _, line := range strings.Split(result.Output, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) != 3 {
			continue
		}
		name, err1 := base64.StdEncoding.DecodeString(fields[0])
		full, err2 := base64.StdEncoding.DecodeString(fields[1])
		if err1 != nil || err2 != nil {
			return nil, failure(codeBroken, "The workspace machine returned a folder listing that could not be read.")
		}
		out = append(out, entry{name: strings.ToValidUTF8(string(name), "�"), path: strings.ToValidUTF8(string(full), "�"),
			folder: fields[2] == "d"})
	}
	return out, nil
}

// sizeOf is the shell fragment that sets size to the size of the file "$p" names, on GNU and BSD systems alike.
const sizeOf = `size=$(stat -c %s "$p" 2>/dev/null || stat -f %z "$p" 2>/dev/null || wc -c < "$p" 2>/dev/null) || { printf '` +
	markError + `EACCES\n'; exit 46; }
size=$(printf '%s' "$size" | tr -d ' ')`

// decoded returns the base64 payload of output after its marker lines.
func decoded(output string) ([]byte, error) {
	var payload strings.Builder
	for _, line := range strings.Split(output, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "__ICEBATH_FS_") {
			payload.WriteString(line)
		}
	}
	data, err := base64.StdEncoding.DecodeString(payload.String())
	if err != nil {
		return nil, failure(codeBroken, "The workspace machine returned file data that could not be read.")
	}
	return data, nil
}

func (s *shellPlace) read(ctx context.Context, file string, most, limit int64) ([]byte, int64, string, error) {
	reader := `base64 < "$p"`
	switch {
	case limit == 0:
		// BSD and macOS head refuse a count of 0, and no byte is wanted anyway.
		reader = `:`
	case limit > 0:
		reader = `head -c ` + strconv.FormatInt(limit, 10) + ` < "$p" | base64`
	}
	script := `p=` + quote(file) + `
if [ ! -e "$p" ] && [ ! -L "$p" ]; then printf '` + markError + `ENOENT\n'; exit 44; fi
if [ ! -f "$p" ]; then printf '` + markError + `ENOTREG\n'; exit 45; fi
if [ ! -r "$p" ]; then printf '` + markError + `EACCES\n'; exit 46; fi
` + sizeOf + `
if [ "$size" -gt ` + strconv.FormatInt(most, 10) + ` ]; then printf '` + markError + `EFBIG\n'; exit 47; fi
printf '` + markSize + `%s\n' "$size"
` + reader
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil {
		return nil, 0, "", err
	}
	if result.Code != 0 {
		return nil, 0, "", errorIn(result.Output, codeBroken)
	}
	value, ok := marked(result.Output, markSize)
	size, err := strconv.ParseInt(value, 10, 64)
	if !ok || err != nil {
		return nil, 0, "", failure(codeBroken, "The workspace machine did not report the file size.")
	}
	data, err := decoded(result.Output)
	if err != nil {
		return nil, 0, "", err
	}
	return data, size, file, nil
}

// realOf is the shell function that prints the path its argument leads to with every link resolved (including missing trailing segments
// and dangling links), peeling missing components until an existing folder or link is reached and failing past 40 link hops.
const realOf = `real_of() {
  q=$1; n=0; tail=
  while :; do
    while [ "$q" != / ] && [ ! -e "$q" ] && [ ! -L "$q" ]; do
      tail="/${q##*/}$tail"
      q=${q%/*}; [ -n "$q" ] || q=/
    done
    if [ -L "$q" ]; then
      n=$((n+1)); [ "$n" -gt 40 ] && return 1
      l=$(readlink "$q") || return 1
      case "$l" in
        /*) q="$l$tail" ;;
        *) d=${q%/*}; [ -n "$d" ] || d=/; q="$d/$l$tail" ;;
      esac
      tail=
      continue
    fi
    if [ -d "$q" ]; then
      d=$(cd -P -- "$q" 2>/dev/null && pwd -P) || return 1
      case "$d" in
        /) printf '/%s\n' "${tail#/}" ;;
        *) printf '%s%s\n' "$d" "$tail" ;;
      esac
      return 0
    fi
    d=${q%/*}; [ -n "$d" ] || d=/
    d=$(cd -P -- "$d" 2>/dev/null && pwd -P) || return 1
    case "$d" in
      /) printf '/%s%s\n' "${q##*/}" "$tail" ;;
      *) printf '%s/%s%s\n' "$d" "${q##*/}" "$tail" ;;
    esac
    return 0
  done
}
`

func (s *shellPlace) probe(ctx context.Context, file string) (string, int64, string, error) {
	script := realOf + `p=` + quote(file) + `
target=$(real_of "$p") || { printf '` + markError + `ENOENT\n'; exit 44; }
if [ ! -e "$target" ]; then printf '` + markError + `ENOENT\n'; exit 44; fi
if [ ! -f "$target" ]; then printf '` + markError + `ENOTREG\n'; exit 45; fi
printf '` + markPath + `%s\n' "$(printf '%s' "$target" | base64 | tr -d '\r\n')"
meta=$(stat -c '%s %i %Y %Z' "$target" 2>/dev/null || stat -f '%z %i %m %c' "$target" 2>/dev/null) || { printf '` + markError + `EACCES\n'; exit 46; }
printf '` + markMeta + `%s\n' "$meta"`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil {
		return "", 0, "", err
	}
	if result.Code != 0 {
		return "", 0, "", errorIn(result.Output, codeBroken)
	}
	encoded, ok1 := marked(result.Output, markPath)
	meta, ok2 := marked(result.Output, markMeta)
	resolved, err := base64.StdEncoding.DecodeString(encoded)
	fields := strings.Fields(meta)
	if !ok1 || !ok2 || err != nil || len(fields) == 0 {
		return "", 0, "", failure(codeBroken, "The workspace machine did not report the file details.")
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return "", 0, "", failure(codeBroken, "The workspace machine did not report the file details.")
	}
	// The resolved path is vetted, then read through normalize: a name normalize would rewrite is refused.
	target := string(resolved)
	if steady(target, path.Clean) != target {
		return "", 0, "", failure(codeInvalid, "")
	}
	return target, size, meta, nil
}

func (s *shellPlace) chunk(ctx context.Context, file string, offset, length int64) ([]byte, error) {
	script := `p=` + quote(file) + `
if [ ! -f "$p" ]; then printf '` + markError + `ENOTREG\n'; exit 45; fi
if [ ! -r "$p" ]; then printf '` + markError + `EACCES\n'; exit 46; fi
tail -c +` + strconv.FormatInt(offset+1, 10) + ` < "$p" | head -c ` + strconv.FormatInt(length, 10) + ` | base64`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil {
		return nil, err
	}
	if result.Code != 0 {
		return nil, errorIn(result.Output, codeBroken)
	}
	return decoded(result.Output)
}

func (s *shellPlace) write(ctx context.Context, file, text string) (string, int64, error) {
	if len(text) > writeMost {
		return "", 0, failure(codeTooBig, "The text is larger than the 16 MiB write limit.")
	}
	salt := make([]byte, 6)
	rand.Read(salt)
	parent := path.Dir(file)
	temp := path.Join(parent, "."+path.Base(file)+".icebath-tmp-"+hex.EncodeToString(salt))
	script := `target=` + quote(file) + `
parent=` + quote(parent) + `
tmp=` + quote(temp) + `
if [ ! -d "$parent" ]; then printf '` + markError + `ENOENT\n'; exit 44; fi
if [ -L "$target" ]; then printf '` + markError + `ENOTREG\n'; exit 45; fi
if [ -e "$target" ] && [ ! -f "$target" ]; then printf '` + markError + `ENOTREG\n'; exit 45; fi
mode=
if [ -f "$target" ]; then
  mode=$(stat -c '%a' "$target" 2>/dev/null || stat -f '%Lp' "$target" 2>/dev/null || true)
fi
trap 'rm -f "$tmp"' EXIT HUP INT TERM
cat > "$tmp" || { printf '` + markError + `EACCES\n'; exit 46; }
if [ -n "$mode" ]; then chmod "$mode" "$tmp" 2>/dev/null || true; else chmod 0644 "$tmp" 2>/dev/null || true; fi
mv -f "$tmp" "$target" || { printf '` + markError + `EACCES\n'; exit 46; }`
	result, err := s.run(ctx, script, &text, shellTimeout)
	if err != nil {
		return "", 0, err
	}
	if result.Code != 0 {
		return "", 0, errorIn(result.Output, codeBroken)
	}
	return file, int64(len(text)), nil
}

// renameScript walks a rename's footprint or moves a file without replacing an existing name, judged on the workspace machine. It
// reads its job as JSON on standard input and needs python3, which the atomic no-replace rename calls into.
const renameScript = `import base64, ctypes, errno, json, os, platform, sys
job = json.loads(sys.stdin.read())
def fail(code):
    print("` + markError + `" + code)
    sys.exit(42)
src = job["source"]
if job["mode"] == "walk":
    out = [src]
    if not os.path.lexists(src):
        fail("ENOENT")
    if os.path.isdir(src) and not os.path.islink(src):
        def walk_error(e):
            fail("ENOENT" if getattr(e, "errno", None) == errno.ENOENT else "EACCES")
        for root, dirs, files in os.walk(src, topdown=True, followlinks=False, onerror=walk_error):
            for item in dirs + files:
                out.append(os.path.join(root, item))
                if len(out) > int(job["most"]):
                    fail("ETOOMANY")
    for p in out:
        print("` + markPath + `" + base64.b64encode(os.fsencode(p)).decode())
    sys.exit(0)
dst = job["destination"]
def map_error(err):
    if err in (errno.EEXIST, errno.ENOTEMPTY, errno.ENOTDIR, errno.EISDIR):
        fail("EEXIST")
    if err == errno.ENOENT:
        fail("ENOENT")
    if err in (errno.EACCES, errno.EPERM):
        fail("EACCES")
    if err in (errno.ENOSYS, errno.EINVAL, getattr(errno, "ENOTSUP", -1), getattr(errno, "EOPNOTSUPP", -1)):
        fail("EFS_UNSUPPORTED")
    fail("EIO")
parent = os.path.dirname(src) or "/"
probe = parent
while probe and probe != "/":
    if os.path.islink(probe):
        fail("ELINKED")
    probe = os.path.dirname(probe)
if not os.path.isdir(parent) or not os.path.lexists(src):
    fail("ENOENT")
if os.path.basename(src) == os.path.basename(dst):
    sys.exit(0)
if os.path.lexists(dst):
    if os.path.basename(src).casefold() == os.path.basename(dst).casefold() and os.path.samestat(os.lstat(src), os.lstat(dst)):
        try:
            os.rename(src, dst)
            sys.exit(0)
        except OSError as exc:
            map_error(exc.errno)
    fail("EEXIST")
src_b, dst_b = os.fsencode(src), os.fsencode(dst)
done = False
numbers = {"x86_64": 316, "amd64": 316, "aarch64": 276, "arm64": 276, "riscv64": 276, "i386": 353, "i686": 353, "armv7l": 382,
           "ppc64": 357, "ppc64le": 357, "s390x": 347}
def tried(rc, quiet):
    global done
    if rc == 0:
        done = True
        return
    err = ctypes.get_errno()
    if err not in quiet:
        map_error(err)
if sys.platform.startswith("linux"):
    libc = ctypes.CDLL(None, use_errno=True)
    fn = getattr(libc, "renameat2", None)
    if fn is not None:
        fn.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
        fn.restype = ctypes.c_int
        ctypes.set_errno(0)
        tried(fn(-100, src_b, -100, dst_b, 1), (errno.ENOSYS, errno.EINVAL))
    else:
        call = getattr(libc, "syscall", None)
        number = numbers.get(platform.machine().lower())
        if call is not None and number is not None:
            call.argtypes = [ctypes.c_long, ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
            call.restype = ctypes.c_long
            ctypes.set_errno(0)
            tried(call(number, -100, src_b, -100, dst_b, 1), (errno.ENOSYS, errno.EINVAL))
elif sys.platform == "darwin":
    libc = ctypes.CDLL(None, use_errno=True)
    fn = getattr(libc, "renamex_np", None)
    if fn is not None:
        fn.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_uint]
        fn.restype = ctypes.c_int
        ctypes.set_errno(0)
        tried(fn(src_b, dst_b, 4), (getattr(errno, "ENOTSUP", -1), errno.EINVAL))
if not done and (os.path.islink(src) or not os.path.isdir(src)):
    try:
        os.link(src, dst, follow_symlinks=False)
        os.unlink(src)
        done = True
    except FileExistsError:
        fail("EEXIST")
    except OSError:
        pass
if not done:
    if os.path.lexists(dst):
        fail("EEXIST")
    try:
        os.rename(src, dst)
    except OSError as exc:
        map_error(exc.errno)
`

// python runs renameScript with job, mapping a missing python3 to codeUnsupported.
func (s *shellPlace) python(ctx context.Context, job map[string]any) (*terminal.Result, error) {
	payload, err := json.Marshal(job)
	if err != nil {
		return nil, failure(codeBroken, "")
	}
	input := string(payload)
	result, err := s.run(ctx, "python3 -c "+quote(renameScript), &input, shellTimeout)
	if err != nil {
		return nil, err
	}
	if result.Code != 0 {
		if _, reported := marked(result.Output, markError); !reported && strings.Contains(strings.ToLower(result.Output), "python3") {
			s.facts.setRenames(false)
			return nil, failure(codeUnsupported, "")
		}
		return nil, errorIn(result.Output, codeBroken)
	}
	s.facts.setRenames(true)
	return result, nil
}

func (s *shellPlace) footprint(ctx context.Context, file string) ([]string, error) {
	result, err := s.python(ctx, map[string]any{"mode": "walk", "source": file, "most": renameMost})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(result.Output, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), markPath); ok {
			decoded, err := base64.StdEncoding.DecodeString(value)
			if err != nil {
				return nil, failure(codeBroken, "")
			}
			out = append(out, string(decoded))
		}
	}
	if len(out) == 0 {
		return nil, failure(codeBroken, "")
	}
	return out, nil
}

func (s *shellPlace) isLink(ctx context.Context, file string) bool {
	result, err := s.run(ctx, `[ -L `+quote(file)+` ]`, nil, probeTimeout)
	return err == nil && result.Code == 0
}

func (s *shellPlace) rename(ctx context.Context, file, destination string) error {
	_, err := s.python(ctx, map[string]any{"mode": "move", "source": file, "destination": destination})
	return err
}

func (s *shellPlace) gitRoot(ctx context.Context, file string) string {
	script := `p=` + quote(file) + `
[ -d "$p" ] || p=${p%/*}
while [ -n "$p" ]; do
  if [ -e "$p/.git" ]; then printf '%s\n' "$p"; exit 0; fi
  [ "$p" = / ] && break
  p=${p%/*}; [ -n "$p" ] || p=/
done
exit 1`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil || result.Code != 0 {
		return ""
	}
	return strings.TrimSpace(result.Output)
}

func (s *shellPlace) gitHead(ctx context.Context, root string) string {
	script := `r=` + quote(root) + `
g="$r/.git"
if [ -f "$g" ]; then
  d=$(head -c ` + strconv.Itoa(headMost) + ` "$g" | sed -n 's/^gitdir:[[:space:]]*//p' | head -n 1)
  [ -n "$d" ] || exit 1
  case "$d" in /*) g=$d ;; *) g="$r/$d" ;; esac
fi
[ -f "$g/HEAD" ] || exit 1
head -c ` + strconv.Itoa(headMost) + ` "$g/HEAD"`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil || result.Code != 0 {
		return ""
	}
	return result.Output
}

// resolve resolves the links along file on the workspace machine (including dangling links and missing trailing components), returning ""
// if resolution fails so callers never proceed with an unverified lexical path.
func (s *shellPlace) resolve(ctx context.Context, file string) string {
	script := realOf + `p=` + quote(file) + `
real=$(real_of "$p") || exit 1
printf '` + markPath + `%s\n' "$(printf '%s' "$real" | base64 | tr -d '\r\n')"`
	result, err := s.run(ctx, script, nil, shellTimeout)
	if err != nil || result.Code != 0 {
		return ""
	}
	encoded, ok := marked(result.Output, markPath)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || !strings.HasPrefix(string(decoded), "/") {
		return ""
	}
	return path.Clean(string(decoded))
}

// renames probes for python3 once per environment. A transport failure or timeout reports false without remembering it, so the probe
// runs again once the connection recovers.
func (s *shellPlace) renames(ctx context.Context) bool {
	if known, ok := s.facts.renamesKnown(); ok {
		return known
	}
	result, err := s.run(ctx, "command -v python3 >/dev/null 2>&1 && printf __ICEBATH_PY3_OK__ || printf __ICEBATH_PY3_MISSING__", nil,
		probeTimeout)
	if err != nil {
		return false
	}
	switch {
	case strings.Contains(result.Output, "__ICEBATH_PY3_OK__"):
		s.facts.setRenames(true)
		return true
	case strings.Contains(result.Output, "__ICEBATH_PY3_MISSING__"):
		s.facts.setRenames(false)
	}
	return false
}
