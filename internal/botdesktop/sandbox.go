package botdesktop

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Default user for desktop and browser processes inside the sandbox image.
const DesktopUser = "pn"

// Binaries required inside a sandbox for desktop support.
var sandboxRequired = []string{"Xvnc", "xfwm4", "xfce4-panel", "xfdesktop", "xfsettingsd", "dbus-run-session", "xauth", "xdpyinfo", "xprop"}

//go:embed launcher.sh
var launcherScript []byte

//go:embed wallpaper.png
var wallpaperPNG []byte

// Cached capabilities probed per sandbox environment, which belongs to one profile.
type facts struct {
	mu       sync.Mutex
	user     *string
	home     string
	chromium *string
	// browser is the profile's browser user data folder, empty until found.
	browser string
}

func (d *Desktop) factsOf(env terminal.Environment) *facts {
	f, _ := d.facts.LoadOrStore(env, &facts{})
	return f.(*facts)
}

// remoteDir returns the profile's desktop state folder inside the sandbox (see stateIn).
func (d *Desktop) remoteDir(env terminal.Environment, cfg *config.Config) (string, error) {
	home, err := d.home(env)
	if err != nil {
		return "", err
	}
	return stateIn(env.TempDir(), home, cfg), nil
}

// Maximum profile tag length for desktop state folders, keeping the Unix socket path well under the 107-byte limit.
const stateTag = 40

// stateIn returns the profile's desktop state folder under temp for a desktop user with home directory home.
// Each user gets an account-hashed parent directory so accounts do not collide in a shared temp directory, and each profile gets a unique
// subdirectory via terminal.ProfileTag so profiles and hosts sharing a machine never share a desktop. Long profile names are truncated
// while preserving the trailing hash suffix.
func stateIn(temp, home string, cfg *config.Config) string {
	tag := terminal.ProfileTag(cfg)
	if len(tag) > stateTag {
		// The tag ends in a dash and 12 hex digits.
		sum := tag[len(tag)-13:]
		tag = strings.TrimRight(tag[:stateTag-len(sum)], "._-") + sum
	}
	account := sha256.Sum256([]byte(home))
	return strings.TrimRight(cmp.Or(temp, "/tmp"), "/") + "/icebath-bot-desktop-" + hex.EncodeToString(account[:])[:8] + "/" + tag
}

func (d *Desktop) runIn(env terminal.Environment, argv []string, vars map[string]string, timeout time.Duration, stdin []byte) (*terminal.RunResult, error) {
	user, err := d.user(env)
	if err != nil {
		return nil, err
	}
	return terminal.RunIn(context.Background(), env, argv, vars, user, timeout, stdin)
}

// user returns DesktopUser if present in the sandbox, or an empty string to use the default exec user.
func (d *Desktop) user(env terminal.Environment) (string, error) {
	f := d.factsOf(env)
	f.mu.Lock()
	cached := f.user
	f.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	probe, err := terminal.RunIn(context.Background(), env, []string{"id", "-u", DesktopUser}, nil, "", 15*time.Second, nil)
	if err != nil {
		return "", err
	}
	user := ""
	if probe.Code == 0 {
		user = DesktopUser
	}
	f.mu.Lock()
	f.user = &user
	f.mu.Unlock()
	return user, nil
}

// User returns the sandbox user for desktop and browser processes.
func (d *Desktop) User(env terminal.Environment) (string, error) { return d.user(env) }

func text(b []byte) string { return strings.ToValidUTF8(string(b), "�") }

// home returns the desktop user's home directory inside the sandbox.
func (d *Desktop) home(env terminal.Environment) (string, error) {
	f := d.factsOf(env)
	f.mu.Lock()
	cached := f.home
	f.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	user, err := d.user(env)
	if err != nil {
		return "", err
	}
	out, err := d.runIn(env, []string{"bash", "-c", `printf %s "$HOME"`}, nil, 15*time.Second, nil)
	if err != nil {
		return "", err
	}
	home := ""
	if out.Code == 0 {
		home = strings.TrimSpace(text(out.Stdout))
	}
	if !strings.HasPrefix(home, "/") {
		home = "/root"
		if user != "" {
			home = "/home/" + DesktopUser
		}
	}
	f.mu.Lock()
	f.home = home
	f.mu.Unlock()
	return home, nil
}

// Shell snippet run as the desktop user to create the first writable folder (or the fallback) with 0700 permissions and print its path.
const browserMade = `umask 077; if [ -n "$1" ] && mkdir -p -- "$1" 2>/dev/null && [ -w "$1" ]; then printf %s "$1"; ` +
	`else mkdir -p -- "$2" && printf %s "$2"; fi`

// SandboxProfile returns the profile's browser user data folder inside the sandbox, creating it if missing. It prefers
// bot-desktop/browser-profile inside the profile's sandbox folder (terminal.Backend.ProfileHome) so it stays isolated alongside other
// profile data, falling back to a per-profile folder under the desktop user's home (see browserFolders). Each profile and host gets its
// own directory so they never share cookies, sign-ins, or browser profile locks.
func (d *Desktop) SandboxProfile(cfg *config.Config, env terminal.Environment) (string, error) {
	f := d.factsOf(env)
	f.mu.Lock()
	cached := f.browser
	f.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	home, err := d.home(env)
	if err != nil {
		return "", err
	}
	folder := ""
	if backend, ok := d.terminal.Named(cfg, env.Backend()); ok {
		folder = backend.ProfileHome(cfg)
	}
	own, fallback := browserFolders(folder, home, cfg)
	out, err := d.runIn(env, []string{"bash", "-c", browserMade, "icebath-browser-profile", own, fallback}, nil, 15*time.Second, nil)
	if err != nil {
		return "", err
	}
	made := strings.TrimSpace(text(out.Stdout))
	if out.Code != 0 || (made != own && made != fallback) {
		return "", fmt.Errorf("Failed to create the browser profile folder %s in the sandbox: %s", fallback,
			cmp.Or(strings.TrimSpace(text(out.Stderr)), fmt.Sprintf("exit code %d.", out.Code)))
	}
	f.mu.Lock()
	f.browser = made
	f.mu.Unlock()
	return made, nil
}

// browserFolders returns the preferred and fallback browser user data folders for the profile inside the sandbox. The preferred path
// sits under folder (terminal.Backend.ProfileHome, with ~ expanded against home), or is empty when folder is neither absolute nor under ~/.
// The fallback is .icebath-desktop/<profile tag>/browser-profile under home, separate from any local icebath installation.
func browserFolders(folder, home string, cfg *config.Config) (string, string) {
	home = strings.TrimRight(home, "/")
	fallback := home + "/.icebath-desktop/" + terminal.ProfileTag(cfg) + "/browser-profile"
	switch folder = strings.TrimSpace(folder); {
	case folder == "~" || strings.HasPrefix(folder, "~/"):
		folder = home + folder[1:]
	case !strings.HasPrefix(folder, "/"):
		return "", fallback
	}
	return path.Clean(folder) + "/bot-desktop/browser-profile", fallback
}

const chromiumProbe = `for d in "${PLAYWRIGHT_BROWSERS_PATH:-}" /opt/playwright "$HOME/.cache/ms-playwright"; do` +
	` [ -n "$d" ] || continue;` +
	` for c in "$d"/chromium-*/chrome-linux/chrome "$d"/chromium-*/chrome-linux64/chrome; do` +
	` [ -x "$c" ] && { printf %s "$c"; exit 0; }; done; done; exit 1`

// SandboxChromium returns the Playwright Chromium binary inside the sandbox, or empty if absent.
func (d *Desktop) SandboxChromium(env terminal.Environment) (string, error) {
	f := d.factsOf(env)
	f.mu.Lock()
	cached := f.chromium
	f.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	out, err := d.runIn(env, []string{"bash", "-c", chromiumProbe}, nil, 20*time.Second, nil)
	if err != nil {
		return "", err
	}
	exe := ""
	if out.Code == 0 {
		exe = strings.TrimSpace(text(out.Stdout))
	}
	f.mu.Lock()
	f.chromium = &exe
	f.mu.Unlock()
	return exe, nil
}

// SeedSandboxProfile writes quiet browser preferences inside the sandbox.
func (d *Desktop) SeedSandboxProfile(env terminal.Environment, dir string) error {
	return browser.SeedRemote(dir, true, func(argv []string, stdin []byte) ([]byte, int, error) {
		out, err := d.runIn(env, argv, nil, 30*time.Second, stdin)
		if err != nil {
			return nil, 0, err
		}
		return out.Stdout, out.Code, nil
	})
}

// missingScript returns the shell snippet printing missing desktop binaries.
func missingScript() string {
	return "for b in " + strings.Join(sandboxRequired, " ") + `; do command -v "$b" >/dev/null 2>&1 || echo "$b"; done`
}

// sandboxMissing returns desktop binaries missing from PATH inside the sandbox.
func (d *Desktop) sandboxMissing(env terminal.Environment) ([]string, error) {
	out, err := d.runIn(env, []string{"bash", "-c", missingScript()}, nil, 20*time.Second, nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(text(out.Stdout)), nil
}

// Delimiter between missing binaries and published env output.
const surveyMark = "--- icebath bot desktop published ---"

// sandboxSurvey checks missing binaries and published env vars in one command, falling back to separate calls if needed.
func (d *Desktop) sandboxSurvey(cfg *config.Config, env terminal.Environment, dir string) ([]string, map[string]string, error) {
	script := missingScript() + "\nprintf '%s\\n' " + strs.Quote(surveyMark) + "\n" + publishedScript(dir)
	out, err := d.runIn(env, []string{"bash", "-c", script}, nil, 35*time.Second, nil)
	if err != nil {
		return nil, nil, err
	}
	lacking, rest, found := strings.Cut(text(out.Stdout), surveyMark+"\n")
	if !found {
		// Fall back to separate commands if the shell printed extra output.
		missing, err := d.sandboxMissing(env)
		if err != nil {
			return nil, nil, err
		}
		published, err := d.sandboxPublished(cfg, env, dir)
		return missing, published, err
	}
	return strings.Fields(lacking), d.published(cfg, out.Code, rest), nil
}

// parseEnv parses KEY=VALUE lines, ignoring lines without '='.
func parseEnv(raw string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// sandboxPublished reads published desktop env vars and releases any abandoned human lease.
func (d *Desktop) sandboxPublished(cfg *config.Config, env terminal.Environment, dir string) (map[string]string, error) {
	out, err := d.runIn(env, []string{"bash", "-c", publishedScript(dir)}, nil, 15*time.Second, nil)
	if err != nil {
		return nil, err
	}
	return d.published(cfg, out.Code, text(out.Stdout)), nil
}

// publishedScript prints published env if the launcher is alive, otherwise prints and deletes handbackFile.
func publishedScript(dir string) string {
	q := strs.Quote(dir)
	return "if kill -0 $(cat " + q + "/launcher.pid 2>/dev/null) 2>/dev/null && test -S " + q + "/rfb.sock\nthen cat " + q + "/env; exit; fi\ncat " +
		q + "/" + handbackFile + " 2>/dev/null && rm -f " + q + "/" + handbackFile + "\nexit 3\n"
}

// published parses publishedScript output and releases any abandoned human lease.
func (d *Desktop) published(cfg *config.Config, code int, printed string) map[string]string {
	if code == 3 {
		d.handBack(cfg, printed)
	}
	if code != 0 {
		return map[string]string{}
	}
	return parseEnv(printed)
}

// tail returns the last n characters of b for log fields.
func tail(b []byte, n int) string {
	return strs.Tail(text(b), n)
}

// imageAdvice returns setup instructions for getting desktop support into a sandbox image.
func (d *Desktop) imageAdvice(cfg *config.Config, backend string) string {
	setting := map[string]string{"docker": "Image on the Docker page in /sandbox", "modal": "Image on the Modal page in /sandbox",
		"daytona": "Image on the Daytona page in /sandbox", "vercel_sandbox": "Image on the Vercel Sandbox page in /sandbox",
		"singularity": "Image on the Singularity/Apptainer page in /sandbox to docker://" + sandbox.Image}[backend]
	switch {
	case backend == "ssh":
		return "Install TigerVNC and the Xfce core on the SSH host."
	case backend == "singularity":
		return "Set " + setting + " (the icebath-built sandbox image includes desktop support)."
	case setting != "":
		return "Set " + setting + " to " + sandbox.Image + " (the icebath-built sandbox image includes desktop support)."
	}
	title := backend
	if found, ok := d.terminal.Named(cfg, backend); ok {
		title = found.Title
	}
	return "Configure the " + title + " sandbox with a desktop-enabled image such as " + sandbox.Image + "."
}

// sandboxStart launches the profile's desktop inside the sandbox and waits for it to publish its environment.
func (d *Desktop) sandboxStart(cfg *config.Config, env terminal.Environment, geometry string, wait time.Duration, exec,
	line string) (map[string]string, error) {
	dir, err := d.remoteDir(env, cfg)
	if err != nil {
		return nil, err
	}
	live, err := d.sandboxPublished(cfg, env, dir)
	if err != nil {
		return nil, err
	}
	if live["DISPLAY"] != "" {
		return live, d.mark(cfg, env, dir, live)
	}
	if _, err := d.sandboxStop(cfg, env); err != nil {
		return nil, err
	}
	missing, err := d.sandboxMissing(env)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("The command sandbox is missing %s for the agent desktop. %s "+
			"Or set Location in /desktop to Local.", strings.Join(missing, ", "), d.imageAdvice(cfg, env.Backend()))
	}
	q := strs.Quote(dir)
	// Create both the per-account parent folder and the profile state folder with 0700 permissions.
	seed := "set -e\numask 077\nrm -rf " + q + "\nmkdir -p " + q + "\ncd " + q + "\n" +
		"echo " + strs.Quote(base64.StdEncoding.EncodeToString(launcherScript)) + " | base64 -d > launcher.sh\n" +
		"echo " + strs.Quote(base64.StdEncoding.EncodeToString(wallpaperPNG)) + " | base64 -d > wallpaper.png\n" +
		"cat > " + idleFile + "\n" +
		"chmod 0700 . launcher.sh"
	// Write initial idle rule, since startup counts as activity.
	out, err := d.runIn(env, []string{"bash", "-c", seed}, nil, 30*time.Second, []byte(d.rule(cfg)+"unused=0\n"))
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, errors.New("Failed to initialize the agent desktop directory in the sandbox: " + strings.TrimSpace(text(out.Stderr)))
	}
	vars := sandboxVars(cfg, dir, geometry, exec, line)
	spawn := "cd " + q + " && setsid -f bash -c 'echo $$ > launcher.pid; exec bash launcher.sh' > launcher.log 2>&1 < /dev/null\n" +
		"for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s launcher.pid ] && break\nsleep 0.1\ndone\n[ -s launcher.pid ]"
	if out, err = d.runIn(env, []string{"bash", "-c", spawn}, vars, 30*time.Second, nil); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, errors.New("Failed to start the agent desktop in the sandbox: " + strings.TrimSpace(text(out.Stderr)))
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		got, err := d.sandboxPublished(cfg, env, dir)
		if err != nil {
			return nil, err
		}
		if got["DISPLAY"] != "" {
			log.Info().Msgf("Agent desktop for profile %s started inside %s on %s", cfg.Profile(), env.Backend(), got["DISPLAY"])
			return got, d.mark(cfg, env, dir, got)
		}
		time.Sleep(250 * time.Millisecond)
	}
	end, err := d.runIn(env, []string{"tail", "-c", "2000", dir + "/" + LauncherLog}, nil, 10*time.Second, nil)
	if err != nil {
		return nil, err
	}
	if _, err := d.sandboxStop(cfg, env); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("The agent desktop in the sandbox did not start within %s. Log tail:\n%s", strs.Span(wait.Round(time.Second)), text(end.Stdout))
}

// sandboxVars builds the launcher environment variables for the sandbox desktop in dir. Because a shared sandbox host can serve multiple
// profiles or users and X display numbers are host-wide, the launcher picks the first unused display between displayMin and displayMax.
func sandboxVars(cfg *config.Config, dir, geometry, exec, line string) map[string]string {
	vars := map[string]string{"ICEBATH_BD_PROFILE": cfg.Profile(), "ICEBATH_BD_DISPLAY_NUM": strconv.Itoa(displayMin),
		"ICEBATH_BD_DISPLAY_MAX": strconv.Itoa(displayMax), "ICEBATH_BD_SOCKET": dir + "/rfb.sock", "ICEBATH_BD_XAUTH": dir + "/Xauthority",
		"ICEBATH_BD_ENV_FILE": dir + "/env", "ICEBATH_BD_CONFIG_HOME": dir + "/xdg", "ICEBATH_BD_GEOMETRY": geometry,
		"ICEBATH_BD_WALLPAPER": dir + "/wallpaper.png"}
	if exec != "" && line != "" {
		vars["ICEBATH_BD_BROWSER_EXEC"], vars["ICEBATH_BD_BROWSER_EXEC_LINE"] = exec, line
	}
	return vars
}

// marker records host-side metadata for an active sandbox desktop.
type marker struct {
	Display   string `json:"display"`
	Dir       string `json:"dir"`
	Profile   string `json:"profile"`
	Backend   string `json:"backend"`
	Container string `json:"container,omitempty"`
	Docker    string `json:"docker,omitempty"`
}

func markerPath(cfg *config.Config) string { return filepath.Join(StateDir(cfg), "sandbox.json") }

// readMarker reads the profile's sandbox marker, or nil if missing or unreadable.
func readMarker(cfg *config.Config) *marker {
	raw, err := os.ReadFile(markerPath(cfg))
	if err != nil {
		return nil
	}
	var m marker
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &m) != nil {
		return nil
	}
	return &m
}

// mark saves the sandbox marker file for a running sandbox desktop.
func (d *Desktop) mark(cfg *config.Config, env terminal.Environment, dir string, live map[string]string) error {
	m := marker{Display: live["DISPLAY"], Dir: dir, Profile: cfg.Profile(), Backend: env.Backend()}
	if boxed, ok := env.(terminal.Boxed); ok {
		m.Container, m.Docker = boxed.Box()
		if m.Container == "" {
			m.Docker = ""
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return fsx.Write(markerPath(cfg), data, 0o600)
}

func dropMarker(cfg *config.Config) error {
	if err := os.Remove(markerPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Cached container liveness result.
type aliveEntry struct {
	at    time.Time
	alive bool
}

// markerAlive checks whether the container referenced in m is still running (cached for 5 seconds).
func (d *Desktop) markerAlive(cfg *config.Config, m *marker) bool {
	if m.Container == "" {
		return true
	}
	d.mu.Lock()
	cached, ok := d.alive[m.Container]
	d.mu.Unlock()
	if ok && time.Since(cached.at) < 5*time.Second {
		return cached.alive
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	env := d.terminal.ChildEnv(cfg, nil)
	cmd := exec.CommandContext(ctx, cmp.Or(m.Docker, packages.Which("docker", env["PATH"]), "docker"), "inspect", "-f", "{{.State.Running}}", m.Container)
	cmd.Env = proc.Environ(env)
	out, err := cmd.Output()
	alive := err == nil && strings.TrimSpace(string(out)) == "true"
	d.mu.Lock()
	d.alive[m.Container] = aliveEntry{time.Now(), alive}
	d.mu.Unlock()
	return alive
}

// sandboxStop terminates the launcher and processes using the sandbox desktop directory, releasing any abandoned lease.
func (d *Desktop) sandboxStop(cfg *config.Config, env terminal.Environment) (bool, error) {
	dir, err := d.remoteDir(env, cfg)
	if err != nil {
		return false, err
	}
	q, pattern := strs.Quote(dir), strs.Quote(dir+"/")
	script := "\ncat " + q + "/" + handbackFile + " 2>/dev/null && rm -f " + q + "/" + handbackFile + "\n" +
		"live=0\np=$(cat " + q + "/launcher.pid 2>/dev/null)\n" +
		"if [ -n \"$p\" ] && kill -0 \"$p\" 2>/dev/null\nthen live=1\nkill -TERM -- -\"$p\" 2>/dev/null || kill -TERM \"$p\" 2>/dev/null\nfi\n" +
		"for pid in $(pgrep -f -- " + pattern + " 2>/dev/null); do [ \"$pid\" != \"$$\" ] && { live=1; kill -TERM \"$pid\" 2>/dev/null; }; done\n" +
		"sleep 0.5\n" +
		"for pid in $(pgrep -f -- " + pattern + " 2>/dev/null); do [ \"$pid\" != \"$$\" ] && kill -KILL \"$pid\" 2>/dev/null; done\n" +
		"rm -f " + q + "/env " + q + "/launcher.pid " + q + "/rfb.sock\n" +
		"[ \"$live\" = 1 ]\n"
	out, err := d.runIn(env, []string{"bash", "-c", script}, nil, 30*time.Second, nil)
	if err != nil {
		return false, err
	}
	d.handBack(cfg, text(out.Stdout))
	if err := dropMarker(cfg); err != nil {
		return false, err
	}
	return out.Code == 0, nil
}

// Python script to capture and resize a JPEG screenshot of the sandbox X display.
const grabScript = `
import io, sys
from PIL import ImageGrab
img = ImageGrab.grab(xdisplay=sys.argv[1])
img.thumbnail((int(sys.argv[2]), int(sys.argv[3])))
buf = io.BytesIO()
img.convert("RGB").save(buf, "JPEG", quality=int(sys.argv[4]), optimize=True)
sys.stdout.buffer.write(buf.getvalue())
`

// sandboxGrab captures a JPEG screenshot inside the sandbox, or nil on failure.
func (d *Desktop) sandboxGrab(env terminal.Environment, published map[string]string, width, height, quality int) []byte {
	display := published["DISPLAY"]
	if display == "" {
		return nil
	}
	vars := map[string]string{}
	for _, k := range []string{"DISPLAY", "XAUTHORITY"} {
		if v, ok := published[k]; ok {
			vars[k] = v
		}
	}
	out, err := d.runIn(env, []string{"python3", "-c", grabScript, display, fmt.Sprint(width), fmt.Sprint(height), fmt.Sprint(quality)}, vars,
		20*time.Second, nil)
	if err != nil {
		log.Debug().Err(err).Msg("sandbox screen grab failed")
		return nil
	}
	if out.Code != 0 || !bytes.HasPrefix(out.Stdout, []byte{0xff, 0xd8}) {
		log.Debug().Msg("sandbox screen grab failed: " + tail(out.Stderr, 300))
		return nil
	}
	return out.Stdout
}

// DisplayCommand builds a host command and environment to run argv on the sandbox desktop.
func (d *Desktop) DisplayCommand(env terminal.Environment, vars map[string]string, argv []string, what string) ([]string, map[string]string, error) {
	user, err := d.user(env)
	if err != nil {
		return nil, nil, err
	}
	full := terminal.RemoteCommand(env, argv, vars, user, true)
	if full == nil {
		return nil, nil, fmt.Errorf("The %q sandbox does not support %s.", env.Backend(), what)
	}
	return full, maps.Clone(terminal.ExecVars(env)), nil
}
