package cua

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shell runs commands on the user's own computer, which has its own cua-driver. Each command carries the grant of the tool call
// that runs it.
type Shell interface {
	Execute(ctx context.Context, command string, opts terminal.Exec) (*terminal.Result, error)
	// FetchFile copies a regular file of at most max bytes from the user's computer to local.
	FetchFile(ctx context.Context, remote, local string, max int) error
}

// Asker is a Shell that reports whether a command may run there without asking the user. Teardown skips stopping the driver when it
// would have to ask, since asking at chat close is wrong; the driver's idle watchdog stops it instead.
type Asker interface {
	Unasked() bool
}

const (
	// Program run on the user's computer.
	deviceProgram = "cua-driver"
	// Largest screenshot copied back from the user's computer.
	deviceShotMax = 32 << 20
	// Time allowed for the driver to start and answer status there.
	deviceStartLimit = 60 * time.Second
	// Unix socket paths are capped near 104 bytes, so a deeper temporary folder falls back to /tmp.
	deviceSocketDir = 80
	// Minutes without a call after which the driver on the user's computer stops itself.
	deviceIdle = 10
)

// Tools whose screenshot is written to a file on the user's computer and copied back, instead of riding the shell's output limit.
var deviceShots = map[string]bool{"get_window_state": true, "get_desktop_state": true}

// deviceList is the MCP handshake followed by tools/list, piped through cua-driver mcp in one command.
var deviceList = func() string {
	var b strings.Builder
	for _, m := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "icebath", "version": "1"}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
	} {
		line, _ := json.Marshal(m)
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}()

// device speaks to the cua-driver on the user's computer through its shell: a private cua-driver serve daemon on a socket in that
// computer's temporary folder, reused while it answers status, with one cua-driver call per tool call.
type device struct {
	shell  Shell
	config *config.Config
	temp   string
	socket string
}

func newDevice(shell Shell, cfg *config.Config, temp string) *device {
	temp = cmp.Or(strings.TrimRight(temp, "/"), "/tmp")
	dir := temp
	if len(dir) > deviceSocketDir {
		dir = "/tmp"
	}
	return &device{shell: shell, config: cfg, temp: temp, socket: dir + "/icua-" + strs.Random(5) + ".sock"}
}

// run executes script in the temporary folder on the user's computer.
func (d *device) run(ctx context.Context, script string, timeout time.Duration, stdin *string) (*terminal.Result, error) {
	return d.shell.Execute(ctx, script, terminal.Exec{Cwd: d.temp, Timeout: max(time.Second, timeout), Stdin: stdin, Raw: true})
}

// heartbeat is the file every call touches so the idle watchdog knows the driver is in use.
func (d *device) heartbeat() string { return strs.Quote(d.socket + ".alive") }

// driver formats a cua-driver command bound to this device's socket.
func (d *device) driver(args ...string) string {
	return strs.Quote(append(append([]string{deviceProgram}, args...), "--socket", d.socket)...)
}

// watched returns the daemon command under a watchdog that stops it once no call touched the heartbeat for deviceIdle minutes. Nothing
// on this side can reach the daemon after the app quits, the grant ends, or icebath goes away, so it must not outlive its use.
func (d *device) watched() string {
	serve := d.driver("serve", "--no-permissions-gate", "--permission-mode", cuconfig.Standard)
	beat := d.heartbeat()
	return fmt.Sprintf("%s & d=$!; while kill -0 $d 2>/dev/null; do sleep 30; if [ ! -e %s ] || [ -n \"$(find %s -mmin +%d 2>/dev/null)\" ]; "+
		"then %s >/dev/null 2>&1; kill $d 2>/dev/null; fi; done; rm -f %s", serve, beat, beat, deviceIdle, d.driver("stop"), beat)
}

// start launches or reuses the daemon on the user's computer and reads its tool list into s.
func (d *device) start(ctx context.Context, s *session) error {
	logFile := strs.Quote(d.socket + ".log")
	script := fmt.Sprintf("touch %s; %s >/dev/null 2>&1 || { nohup sh -c %s >%s 2>&1 </dev/null & }\n"+
		"for _ in $(seq 1 60); do %s >/dev/null 2>&1 && exit 0; sleep 0.5; done\n"+
		"echo 'cua-driver did not start on this computer'; tail -5 %s; exit 1",
		d.heartbeat(), d.driver("status"), strs.Quote(d.watched()), logFile, d.driver("status"), logFile)
	started, err := d.run(ctx, script, deviceStartLimit, nil)
	if err != nil {
		return fmt.Errorf("cua-driver could not start on the user's computer: %w", err)
	}
	if started.Code != 0 {
		return fmt.Errorf("cua-driver could not start on the user's computer: %s", lastRunes(started.Output, 400))
	}
	stdin := deviceList
	listed, err := d.run(ctx, d.driver("mcp"), deviceStartLimit, &stdin)
	if err != nil {
		return fmt.Errorf("cua-driver on the user's computer did not list its tools: %w", err)
	}
	s.record(listedTools(listed.Output))
	return nil
}

// stop stops the daemon and removes its files, unless doing so would mean asking the user.
func (d *device) stop() {
	if asker, ok := d.shell.(Asker); ok && !asker.Unasked() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := fmt.Sprintf("%s >/dev/null 2>&1; rm -f %s %s", d.driver("stop"), d.heartbeat(), strs.Quote(d.socket+".log"))
	if _, err := d.run(ctx, script, 15*time.Second, nil); err != nil {
		log.Debug().Err(err).Msg("cua-driver stop on the user's computer failed")
	}
}

// call runs one driver tool on the user's computer, copying any screenshot it wrote back to this computer.
func (d *device) call(ctx context.Context, s *session, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	payload := map[string]any{}
	for k, v := range args {
		payload[k] = v
	}
	remoteShot := ""
	if deviceShots[name] && (name == "get_window_state" || s.takes(name, "screenshot_out_file")) {
		if given, ok := payload["screenshot_out_file"].(string); ok && given != "" {
			remoteShot = given
		} else {
			remoteShot = d.temp + "/icebath-cua-shot-" + strs.Random(6) + ".png"
			payload["screenshot_out_file"] = remoteShot
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ran, err := d.run(ctx, "touch "+d.heartbeat()+"; "+d.driver("call", name, string(encoded)), max(15*time.Second, timeout), nil)
	if err != nil {
		return nil, fmt.Errorf("cua-driver %s on the user's computer failed: %w", name, err)
	}
	output := strings.TrimSpace(ran.Output)
	parsed, found, err := parseCLI(output, "")
	if errors.Is(err, errDaemonDown) {
		// The daemon died: the next call starts and redeclares a fresh one. This call is not replayed because its outcome is unknown.
		s.started.Store(false)
		return nil, fmt.Errorf("cua-driver on the user's computer stopped during %s", name)
	}
	if !found {
		return nil, fmt.Errorf("cua-driver %s on the user's computer printed no JSON: %s", name, lastRunes(output, 300))
	}
	obj, _ := parsed.(map[string]any)
	written, _ := obj["screenshot_file_path"].(string)
	shot := cmp.Or(written, remoteShot)
	if inline, _ := obj["screenshot_png_b64"].(string); obj == nil || shot == "" || inline != "" {
		return cliEnvelope(parsed, ""), nil
	}
	local, err := os.CreateTemp(terminal.Scratch(d.config.ProfileDir(d.config.Profile())), "cua_device_shot_*.png")
	if err != nil {
		return nil, err
	}
	local.Close()
	defer os.Remove(local.Name())
	if err := d.shell.FetchFile(ctx, shot, local.Name(), deviceShotMax); err != nil {
		if written != "" {
			// The driver wrote a screenshot and it did not arrive, which must never look like a blank capture.
			return nil, fmt.Errorf("the screenshot cua-driver took on the user's computer could not be copied back: %w", err)
		}
		return cliEnvelope(parsed, ""), nil
	}
	if _, err := d.run(ctx, "rm -f "+strs.Quote(shot), 10*time.Second, nil); err != nil {
		log.Debug().Err(err).Msg("removing the screenshot on the user's computer failed")
	}
	obj["screenshot_file_path"] = local.Name()
	return cliEnvelope(obj, local.Name()), nil
}

// listedTools returns the tools/list entries from the MCP replies one command printed, one JSON-RPC message per line.
func listedTools(output string) []any {
	for line := range strings.SplitSeq(output, "\n") {
		var message map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &message) != nil {
			continue
		}
		if id, _ := message["id"].(float64); id == 2 {
			result, _ := message["result"].(map[string]any)
			tools, _ := result["tools"].([]any)
			return tools
		}
	}
	return nil
}

// lastRunes returns at most n trailing runes of text.
func lastRunes(text string, n int) string {
	runes := []rune(text)
	return string(runes[max(0, len(runes)-n):])
}

// Device creates a backend for the cua-driver on the user's own computer, reached through shell with temp as that computer's
// temporary folder. The daemon there always runs in the driver's standard mode: an approval bypass on this side must not lift the
// driver's own limits on someone's personal computer, and a capability file on this computer cannot bound it.
func (d *Driver) Device(cfg *config.Config, shell Shell, temp, mode string) (*Backend, error) {
	if mode == cuconfig.Bounded {
		return nil, errors.New("computer use on the user's computer cannot use Bounded access, because its capability file lives on " +
			"the agent's computer. Set Access to Standard in computer use settings to use the user's computer")
	}
	if mode != cuconfig.Standard && mode != cuconfig.Unrestricted {
		return nil, fmt.Errorf("unsupported cua-driver permission mode: %s", mode)
	}
	b := &Backend{driver: d, config: cfg, Mode: mode, label: "icebath-" + strs.Random(6)}
	b.session = newSession(d, cfg, nil)
	b.session.remote = newDevice(shell, cfg, temp)
	b.session.reset = b.clear
	b.clear()
	return b, nil
}

// Through points a backend for the user's computer at shell, the environment that carries the current call's grant. It has no effect
// on a backend for this computer.
func (b *Backend) Through(shell Shell) {
	if b.session.remote != nil {
		b.session.remote.shell = shell
	}
}
