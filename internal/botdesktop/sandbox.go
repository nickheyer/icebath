package botdesktop

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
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

// Account the desktop and browser run as inside a sandbox image that has it
const DesktopUser = "pn"

// Programs a sandbox needs for a screen
var sandboxRequired = []string{"Xvnc", "xfwm4", "xfce4-panel", "xfdesktop", "xfsettingsd", "dbus-run-session", "xauth", "xdpyinfo", "xprop"}

//go:embed launcher.sh
var launcherScript []byte

//go:embed wallpaper.png
var wallpaperPNG []byte

// What a sandbox is known to have, probed once for each environment
type facts struct {
	mu       sync.Mutex
	user     *string
	home     string
	chromium *string
}

func (d *Desktop) factsOf(env terminal.Environment) *facts {
	f, _ := d.facts.LoadOrStore(env, &facts{})
	return f.(*facts)
}

// Folder of the profile's screen in the sandbox
func remoteDir(env terminal.Environment, profile string) string {
	return strings.TrimRight(cmp.Or(env.TempDir(), "/tmp"), "/") + "/icebath-bot-desktop/" + profile
}

func (d *Desktop) runIn(env terminal.Environment, argv []string, vars map[string]string, timeout time.Duration, stdin []byte) (*terminal.RunResult, error) {
	user, err := d.user(env)
	if err != nil {
		return nil, err
	}
	return terminal.RunIn(context.Background(), env, argv, vars, user, timeout, stdin)
}

// Desktop user when the sandbox has it, empty for the default one of its exec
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

// Desktop user of the sandbox, the account its browser and screen run as
func (d *Desktop) User(env terminal.Environment) (string, error) { return d.user(env) }

func text(b []byte) string { return strings.ToValidUTF8(string(b), "�") }

// Home of the desktop user inside the sandbox, where state outliving a container stop goes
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

// The one user data dir the agent's browser and the dock icon share inside the sandbox
func (d *Desktop) SandboxProfile(env terminal.Environment) (string, error) {
	home, err := d.home(env)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(home, "/") + "/.icebath/bot-desktop/browser-profile", nil
}

const chromiumProbe = `for d in "${PLAYWRIGHT_BROWSERS_PATH:-}" /opt/playwright "$HOME/.cache/ms-playwright"; do` +
	` [ -n "$d" ] || continue;` +
	` for c in "$d"/chromium-*/chrome-linux/chrome "$d"/chromium-*/chrome-linux64/chrome; do` +
	` [ -x "$c" ] && { printf %s "$c"; exit 0; }; done; done; exit 1`

// Playwright Chromium inside the sandbox, empty when its image has none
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

// Writes the quiet preferences into a browser profile inside the sandbox, as the desktop user
func (d *Desktop) SeedSandboxProfile(env terminal.Environment, dir string) error {
	return browser.SeedRemote(dir, true, func(argv []string, stdin []byte) ([]byte, int, error) {
		out, err := d.runIn(env, argv, nil, 30*time.Second, stdin)
		if err != nil {
			return nil, 0, err
		}
		return out.Stdout, out.Code, nil
	})
}

// Script printing the desktop programs the sandbox lacks, one a line
var missingScript = "for b in " + strings.Join(sandboxRequired, " ") + `; do command -v "$b" >/dev/null 2>&1 || echo "$b"; done`

// Desktop programs the sandbox lacks
func (d *Desktop) sandboxMissing(env terminal.Environment) ([]string, error) {
	out, err := d.runIn(env, []string{"bash", "-c", missingScript}, nil, 20*time.Second, nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(text(out.Stdout)), nil
}

// Line a survey of the sandbox prints between the programs it lacks and what the screen published
const surveyMark = "--- icebath bot desktop published ---"

// Desktop programs the sandbox lacks and the variables the live launcher in the folder published, asked in one command rather than one for
// each, as sandboxMissing and sandboxPublished ask them, a user's hold the launcher recorded as abandoned handed back as there
func (d *Desktop) sandboxSurvey(cfg *config.Config, env terminal.Environment, dir string) ([]string, map[string]string, error) {
	script := missingScript + "\nprintf '%s\\n' " + strs.Quote(surveyMark) + "\n" + publishedScript(dir)
	out, err := d.runIn(env, []string{"bash", "-c", script}, nil, 35*time.Second, nil)
	if err != nil {
		return nil, nil, err
	}
	lacking, rest, found := strings.Cut(text(out.Stdout), surveyMark+"\n")
	if !found {
		// A sandbox whose shell printed something else is asked each part on its own
		missing, err := d.sandboxMissing(env)
		if err != nil {
			return nil, nil, err
		}
		published, err := d.sandboxPublished(cfg, env, dir)
		return missing, published, err
	}
	return strings.Fields(lacking), d.published(cfg, out.Code, rest), nil
}

// KEY=VALUE lines, both sides trimmed, lines without an equals sign skipped
func parseEnv(raw string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// Variables the live launcher in the folder published, none while it is down: a user's hold the launcher of a screen that is down
// recorded as abandoned as it stopped the screen idle is handed back
func (d *Desktop) sandboxPublished(cfg *config.Config, env terminal.Environment, dir string) (map[string]string, error) {
	out, err := d.runIn(env, []string{"bash", "-c", publishedScript(dir)}, nil, 15*time.Second, nil)
	if err != nil {
		return nil, err
	}
	return d.published(cfg, out.Code, text(out.Stdout)), nil
}

// Script printing what the live launcher in the folder published and exiting 0, otherwise printing the hold the launcher recorded as
// abandoned, letting go of its record, and exiting 3
func publishedScript(dir string) string {
	q := strs.Quote(dir)
	return "if kill -0 $(cat " + q + "/launcher.pid 2>/dev/null) 2>/dev/null && test -S " + q + "/rfb.sock\nthen cat " + q + "/env; exit; fi\ncat " +
		q + "/" + handbackFile + " 2>/dev/null && rm -f " + q + "/" + handbackFile + "\nexit 3\n"
}

// Variables published as the script of publishedScript answered, by how it exited and what it printed, the abandoned hold it printed handed
// back
func (d *Desktop) published(cfg *config.Config, code int, printed string) map[string]string {
	if code == 3 {
		d.handBack(cfg, printed)
	}
	if code != 0 {
		return map[string]string{}
	}
	return parseEnv(printed)
}

// tail returns the last n characters a program printed, never cutting a character in two. Only log fields use it.
func tail(b []byte, n int) string {
	return strs.Tail(text(b), n)
}

// How a plugin's sandbox gets the desktop stack, empty for a backend icebath ships
func (d *Desktop) imageAdvice(cfg *config.Config, backend string) string {
	setting := map[string]string{"docker": "Image on the Docker page in /sandbox", "modal": "Image on the Modal page in /sandbox",
		"daytona": "Image on the Daytona page in /sandbox", "vercel_sandbox": "Image on the Vercel Sandbox page in /sandbox",
		"singularity": "Image on the Singularity/Apptainer page in /sandbox to docker://" + sandbox.Image}[backend]
	switch {
	case backend == "ssh":
		return "Install TigerVNC and the Xfce core on the SSH host."
	case backend == "singularity":
		return "Set " + setting + ", the sandbox icebath builds, which has the desktop."
	case setting != "":
		return "Set " + setting + " to " + sandbox.Image + ", the sandbox icebath builds, which has the desktop."
	}
	title := backend
	if found, ok := d.terminal.Named(cfg, backend); ok {
		title = found.Title
	}
	return "Give the " + title + " sandbox an image that has the desktop, such as " + sandbox.Image + ", the image icebath builds."
}

// Brings the screen up inside the sandbox, a live one kept, answering the variables it published or why it could not
func (d *Desktop) sandboxStart(cfg *config.Config, env terminal.Environment, profile, geometry string, wait time.Duration, exec, line string) (map[string]string, error) {
	dir := remoteDir(env, profile)
	live, err := d.sandboxPublished(cfg, env, dir)
	if err != nil {
		return nil, err
	}
	if live["DISPLAY"] != "" {
		return live, d.mark(cfg, env, dir, profile, live)
	}
	if _, err := d.sandboxStop(cfg, env, profile); err != nil {
		return nil, err
	}
	missing, err := d.sandboxMissing(env)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("The agent desktop needs %s inside the sandbox where the agent's commands run, and its image does not have them. %s "+
			"Or set Location in /desktop to Local.", strings.Join(missing, ", "), d.imageAdvice(cfg, env.Backend()))
	}
	q := strs.Quote(dir)
	seed := "set -e\nrm -rf " + q + "\nmkdir -p " + q + "\ncd " + q + "\n" +
		"echo " + strs.Quote(base64.StdEncoding.EncodeToString(launcherScript)) + " | base64 -d > launcher.sh\n" +
		"echo " + strs.Quote(base64.StdEncoding.EncodeToString(wallpaperPNG)) + " | base64 -d > wallpaper.png\n" +
		"cat > " + idleFile + "\n" +
		"chmod 0700 . launcher.sh"
	// What the launcher's idle check reads, a start counting as use
	out, err := d.runIn(env, []string{"bash", "-c", seed}, nil, 30*time.Second, []byte(d.rule(cfg)+"unused=0\n"))
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, errors.New("The agent desktop's folder in the sandbox could not be set up: " + strings.TrimSpace(text(out.Stderr)))
	}
	vars := map[string]string{
		"ICEBATH_BD_PROFILE": profile, "ICEBATH_BD_DISPLAY_NUM": "20", "ICEBATH_BD_SOCKET": dir + "/rfb.sock", "ICEBATH_BD_XAUTH": dir + "/Xauthority",
		"ICEBATH_BD_ENV_FILE": dir + "/env", "ICEBATH_BD_CONFIG_HOME": dir + "/xdg", "ICEBATH_BD_GEOMETRY": geometry, "ICEBATH_BD_WALLPAPER": dir + "/wallpaper.png",
	}
	if exec != "" && line != "" {
		vars["ICEBATH_BD_BROWSER_EXEC"], vars["ICEBATH_BD_BROWSER_EXEC_LINE"] = exec, line
	}
	spawn := "cd " + q + " && setsid -f bash -c 'echo $$ > launcher.pid; exec bash launcher.sh' > launcher.log 2>&1 < /dev/null\n" +
		"for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s launcher.pid ] && break\nsleep 0.1\ndone\n[ -s launcher.pid ]"
	if out, err = d.runIn(env, []string{"bash", "-c", spawn}, vars, 30*time.Second, nil); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, errors.New("The agent desktop in the sandbox did not start: " + strings.TrimSpace(text(out.Stderr)))
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		got, err := d.sandboxPublished(cfg, env, dir)
		if err != nil {
			return nil, err
		}
		if got["DISPLAY"] != "" {
			log.Info().Msgf("Bot Desktop for profile %s up inside %s on %s", profile, env.Backend(), got["DISPLAY"])
			return got, d.mark(cfg, env, dir, profile, got)
		}
		time.Sleep(250 * time.Millisecond)
	}
	end, err := d.runIn(env, []string{"tail", "-c", "2000", dir + "/" + LauncherLog}, nil, 10*time.Second, nil)
	if err != nil {
		return nil, err
	}
	if _, err := d.sandboxStop(cfg, env, profile); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("The agent desktop in the sandbox did not come up within %s. The end of its log:\n%s", strs.Span(wait.Round(time.Second)), text(end.Stdout))
}

// Host side record of the sandbox the screen lives in: its display, folder and profile, and the container that holds it
type marker struct {
	Display   string `json:"display"`
	Dir       string `json:"dir"`
	Profile   string `json:"profile"`
	Backend   string `json:"backend"`
	Container string `json:"container,omitempty"`
	Docker    string `json:"docker,omitempty"`
}

func markerPath(cfg *config.Config) string { return filepath.Join(StateDir(cfg), "sandbox.json") }

// Marker of the profile, nil when there is none or it can't be read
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

// Writes the marker of the screen just found up in the sandbox
func (d *Desktop) mark(cfg *config.Config, env terminal.Environment, dir, profile string, live map[string]string) error {
	m := marker{Display: live["DISPLAY"], Dir: dir, Profile: profile, Backend: env.Backend()}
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

// A container answer kept five seconds
type aliveEntry struct {
	at    time.Time
	alive bool
}

// Whether the sandbox the marker of the profile names still exists: a container asked of its program in the profile's environment, which
// names the daemon it runs on, five seconds at a time, any other kind taken as alive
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

// Kills the launcher's session and every process holding the profile's folder in the sandbox, whether something was live: a user's hold
// the launcher recorded as abandoned as it stopped the screen idle is handed back first
func (d *Desktop) sandboxStop(cfg *config.Config, env terminal.Environment, profile string) (bool, error) {
	dir := remoteDir(env, profile)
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

// Program grabbing the sandbox's screen inside it, shrinking it into a box and writing one JPEG to stdout
const grabScript = `
import io, sys
from PIL import ImageGrab
img = ImageGrab.grab(xdisplay=sys.argv[1])
img.thumbnail((int(sys.argv[2]), int(sys.argv[3])))
buf = io.BytesIO()
img.convert("RGB").save(buf, "JPEG", quality=int(sys.argv[4]), optimize=True)
sys.stdout.buffer.write(buf.getvalue())
`

// One JPEG of the sandbox's screen grabbed inside it, where the X socket and its cookie live. nil when the grab fails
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

// Command of this machine running argv as the desktop user on the sandbox's screen with the variables, which name what it is for in a
// refusal, and the variables of this machine it runs with: those of the profile the sandbox's client reads
func (d *Desktop) DisplayCommand(env terminal.Environment, vars map[string]string, argv []string, what string) ([]string, map[string]string, error) {
	user, err := d.user(env)
	if err != nil {
		return nil, nil, err
	}
	full := terminal.RemoteCommand(env, argv, vars, user, true)
	if full == nil {
		return nil, nil, fmt.Errorf("The %q sandbox cannot %s.", env.Backend(), what)
	}
	return full, maps.Clone(terminal.ExecVars(env)), nil
}
