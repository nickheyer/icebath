package extensionsdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Place the agent's commands run, such as a sandbox service or a machine of another network, which a user picks in /sandbox as one of
// icebath's own. icebath runs every command there through a shell of its own: it takes a snapshot of the login shell once, carries the
// folder and the exports from one command to the next, keeps the profile's files the commands need in the place's home, and runs the
// background jobs of the agent inside it, so the place only starts bash with a script and hands back what it writes. Running the agent's
// commands is a matter of trust, so the manifest grants the kind terminal, which the user agrees to as the extension installs:
//
//	grants:
//	  kinds: [terminal]
//	  net: [api.boxes.example]
//	needs: [BOXES_TOKEN]
//
// An extension that stops while a command runs ends the command with words that say so, and an environment it no longer knows once it
// started again is made again under its key, which a place that keeps sandboxes between sessions finds its sandbox again by. As the
// extension unloads, every environment it still holds is cleaned up and every command it runs is stopped. A whole extension, whose service
// answers a command once it ended:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			call := func(ctx context.Context, method, path string, body, out any) error {
//				token, _, _ := host.Env(ctx, "BOXES_TOKEN")
//				data, _ := json.Marshal(body)
//				response, err := host.Fetch(ctx, extensionsdk.Request{Method: method, URL: "https://api.boxes.example" + path,
//					Headers: map[string]string{"Authorization": "Bearer " + token}, Body: data, Timeout: 10 * time.Minute})
//				if err != nil {
//					return err
//				}
//				if response.Status >= 300 {
//					return fmt.Errorf("Boxes answered %d: %s", response.Status, response.Body)
//				}
//				if out == nil {
//					return nil
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.Terminal{
//				Name: "boxes", Title: "Boxes", About: "A sandbox on your Boxes account", Where: "a Boxes sandbox (Linux)",
//				Remote: true, Container: true, Isolated: true, Home: "~/.icebath", Needs: []string{"BOXES_TOKEN"},
//				Create: func(ctx context.Context, spec extensionsdk.TerminalSpec) (*extensionsdk.TerminalMade, error) {
//					var box struct{ ID, Home string }
//					if err := call(ctx, "PUT", "/boxes/"+url.PathEscape(spec.Key), nil, &box); err != nil {
//						return nil, err
//					}
//					return &extensionsdk.TerminalMade{Environment: boxEnv{id: box.ID, call: call}, Home: box.Home}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	type boxEnv struct {
//		id   string
//		call func(ctx context.Context, method, path string, body, out any) error
//	}
//
//	func (b boxEnv) Run(ctx context.Context, run extensionsdk.TerminalRun) (extensionsdk.TerminalProcess, error) {
//		var done struct {
//			Output string
//			Code   int
//		}
//		err := b.call(ctx, "POST", "/boxes/"+b.id+"/exec", map[string]any{"script": run.Script, "login": run.Login,
//			"stdin": string(run.Stdin), "env": run.Env, "timeout": run.Timeout.Seconds()}, &done)
//		if err != nil {
//			return nil, err
//		}
//		return extensionsdk.TerminalEnded([]byte(done.Output), done.Code), nil
//	}
//
//	func (b boxEnv) Cleanup(ctx context.Context, force bool) error {
//		return b.call(ctx, "DELETE", "/boxes/"+b.id, nil, nil)
//	}
//
//	func main() { extensionsdk.Main() }
type Terminal struct {
	// Value of the place setting that picks it, in lower case, what a user calls it, and where commands run as the agent is told it,
	// such as "a Kubernetes pod (Linux)"
	Name  string
	Title string
	About string
	Where string
	// Commands run off this computer, its files are rooted away from this computer's, and it keeps commands away from this computer, so
	// the agent's risky commands run there without asking the user: a word the user relies on, given only of a place that holds it
	Remote    bool
	Container bool
	Isolated  bool
	// Where the place keeps the files of the profile it is handed, such as ~/.icebath, empty for a place that sees this computer's paths,
	// and the folder commands start in when the working folder names none
	Home string
	Cwd  string
	// Variables holding its own credentials, kept from every command of every place, and those it needs set before it can run
	Secrets []string
	Needs   []string
	// Where the place sees the session's folder mounted from this computer, for a place that runs on this computer. Empty for none. A
	// place that mounts it keeps commands away from this computer no more, so risky ones need approval again
	Mount string
	// The sessions of a profile working in one folder share one environment rather than each having its own
	Shared bool
	// A folder under the home of this computer stands for the same one under the home there, as over SSH
	Remaps bool
	// Key of a setting of the extension naming the image its sandboxes start from, empty for a place of no image
	Image string
	// The place can't hand a process its stdin, so icebath puts stdin into the script. And sudo is tried there without a password before
	// the user is asked for one
	Heredoc bool
	Sudo    bool
	// What the environments of the place can do beside running commands, each declared here and implemented by every environment Create
	// makes: move files itself (TerminalFiles), give an argv of this computer that runs inside it (TerminalStreamer, for an extension
	// that runs as a program), tell from a command's output that its sandbox was removed and make it again (TerminalRecoverer), stop an
	// idle sandbox kept between sessions rather than remove it (TerminalIdler), and ready itself before each command (TerminalWaker)
	Files    bool
	Streams  bool
	Recovers bool
	Idles    bool
	Wakes    bool
	// Makes an environment for the key, finding again the one it keeps for the key where it keeps sandboxes between sessions
	Create func(ctx context.Context, spec TerminalSpec) (*TerminalMade, error)
	// Readies the place for the profile ahead of its first command, from the folder a window works in, saying how it goes line by line,
	// and what it does, a sentence. nil for a place with nothing to ready
	Prepare func(ctx context.Context, dir string, say func(line string)) error
	Readies string
	// What was checked of what the place needs, as its page in /sandbox lists it, and why it can't run, from the folder a window works
	// in. Recent lets an answer a few seconds old do. Nil for a place whose needs are all there is to check
	Doctor func(ctx context.Context, dir string, recent bool) ([]TerminalCheck, error)
	// A default image that changed under sandboxes still running the one before, nil for none waiting. And what keeps them on the image
	// they run or with approve moves them to the new one, answering the image chosen. Both nil for a place of no image
	Switch func(ctx context.Context) (*TerminalChange, error)
	Decide func(ctx context.Context, change TerminalChange, approve bool) (string, error)
	// What the place left on its service that outlives icebath, for an uninstall, and what stops or removes one of them. Both nil for a
	// place that leaves nothing. A sandbox that runs and keeps files is two: the one that runs, which Remove stops, and its files
	Left   func(ctx context.Context) ([]TerminalLeftover, error)
	Remove func(ctx context.Context, id string) error
	// Work left as icebath stops, once every environment is gone. nil for none
	Sweep func(ctx context.Context) error
}

// What an environment is made for
type TerminalSpec struct {
	// Key it is kept under, of a session or of every session of the profile, the same each time it is made for them, and the session
	Key     string
	Session string
	// Folder commands start in, the folder of this computer mounted into it, and the folder of this computer the session works in
	Cwd     string
	HostCwd string
	Folder  string
	// Longest a command runs when it names no time
	Timeout time.Duration
	// Made only to see where commands run, cleaned up right after
	Probe bool
	// What the sandbox settings ask for: cores, megabytes of memory and of disk, and files kept from one session to the next
	CPU        float64
	Memory     int
	Disk       int
	Persistent bool
	// Image its sandbox starts from as the settings of the run name it, the value of the setting Image names. Empty for the place's own
	Image string
}

// An environment made, and what icebath is told of it
type TerminalMade struct {
	Environment TerminalEnvironment
	// Folder commands start in, the home of its user, and its folder of temporary files, /tmp when empty
	Cwd  string
	Home string
	Temp string
	// It keeps its files between sessions, it is the session's own, and the file tools may read and write its files on this computer
	Persistent    bool
	SessionScoped bool
	HostFiles     bool
	// The argv its TerminalStreamer gives joins the rest into one line for a remote login shell
	Joined bool
}

// One environment of a place: it runs bash with a script, and is cleaned up
type TerminalEnvironment interface {
	// Starts bash with the script, as a login shell when the run says so, with its stdin and variables
	Run(ctx context.Context, run TerminalRun) (TerminalProcess, error)
	// Removes what it made, a sandbox kept between sessions too when force is set, and stops one kept otherwise
	Cleanup(ctx context.Context, force bool) error
}

// One command: the script bash runs, as a login shell when Login is set, how long it may run, what it reads on its stdin, none when
// empty, and the variables handed it over those of the environment
type TerminalRun struct {
	Script  string
	Login   bool
	Timeout time.Duration
	Stdin   []byte
	Env     map[string]string
}

// A command that runs: what it writes, its standard output and error as one, read until io.EOF once it ended
type TerminalProcess interface {
	io.Reader
	// Its exit code, once it ended and its output was read to the end
	Wait() int
	// Stops it and what it started, at once with no grace when force is set
	Kill(force bool) error
}

// Environment of a place with Files, which moves files itself: writes the bytes into the file from the offset, made with the mode and the
// folders above it made, and reads at most limit bytes of a file from the offset, answering them with the size of the whole file
type TerminalFiles interface {
	Put(ctx context.Context, path string, data []byte, offset int64, mode fs.FileMode) error
	Get(ctx context.Context, path string, offset, limit int64) (data []byte, size int64, err error)
}

// Environment of a place with Streams: the argv of this computer that runs the rest inside it as the user, its stdin kept open when
// interactive, and the variables of the profile that argv's program reads beside those every command of the profile gets
type TerminalStreamer interface {
	Prefix(ctx context.Context, user string, interactive bool) (argv []string, env map[string]string, err error)
}

// Environment of a place with Recovers: whether the output of a command says the sandbox was removed behind the place's back, made again
// when it does
type TerminalRecoverer interface {
	Recover(ctx context.Context, output string) (bool, error)
}

// Environment of a place with Idles: stops its sandbox kept between sessions as it went idle, rather than removing it
type TerminalIdler interface {
	Idle(ctx context.Context) error
}

// Environment of a place with Wakes: readies it before each command, such as starting a stopped sandbox again, whether it was gone and
// was made again
type TerminalWaker interface {
	Wake(ctx context.Context) (recreated bool, err error)
}

// One thing checked of what a place needs: whether it is fine, what was checked, how it stands in a word or two, what was found, what to
// do about it and the key of a setting of the extension that fixes it
type TerminalCheck struct {
	OK      bool
	Label   string
	State   string
	Detail  string
	Fix     string
	Setting string
}

// A default image that changed under sandboxes still running the one before: the image most of them run, the one they would move to, and
// the sandboxes running another
type TerminalChange struct {
	Current   string
	Target    string
	Sandboxes []string
}

// One thing a place left on its service that outlives icebath: what Remove names it by, what it is and where, whether it runs and costs
// while it does, and why it stays whatever the uninstall, empty when it goes
type TerminalLeftover struct {
	ID    string
	Title string
	Where string
	Runs  bool
	Kept  string
}

// A command that already ended, its whole output and its code, for a place whose service answers a command once it ended
func TerminalEnded(output []byte, code int) TerminalProcess {
	return &ended{Reader: bytes.NewReader(output), code: code}
}

type ended struct {
	*bytes.Reader
	code int
}

func (e *ended) Wait() int       { return e.code }
func (e *ended) Kill(bool) error { return nil }

// Most of a command's output one read hands icebath
const readMost = 4 << 20

// The environments a place made and the commands that run in them, by what icebath names them by
type terminals struct {
	// Ends as the place is disposed or the extension unloads, and with it every command and readying under way
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	made   int
	envs   map[string]*TerminalMade
	procs  map[string]*running
}

// A command that runs, what it wrote kept until icebath reads it
type running struct {
	process TerminalProcess
	mu      sync.Mutex
	data    []byte
	// It wrote all it will, and why it stopped writing when that was no end
	over   bool
	failed error
	// Said each time something came or it ended
	nudge chan struct{}
}

// Keeps a command, reading what it writes behind icebath's reads where the extension runs as a program. A module reads it as icebath asks
func (t *terminals) keep(process TerminalProcess) string {
	r := &running{process: process, nudge: make(chan struct{}, 1)}
	t.mu.Lock()
	t.made++
	id := "process" + strconv.Itoa(t.made)
	t.procs[id] = r
	t.mu.Unlock()
	if runtime.GOOS != "wasip1" {
		go r.pump()
	}
	return id
}

// Reads what the command writes until it ended, as it comes
func (r *running) pump() {
	buffer := make([]byte, 64<<10)
	for {
		n, err := r.process.Read(buffer)
		r.mu.Lock()
		r.data = append(r.data, buffer[:n]...)
		if err != nil {
			r.over = true
			if !errors.Is(err, io.EOF) {
				r.failed = err
			}
		}
		r.mu.Unlock()
		select {
		case r.nudge <- struct{}{}:
		default:
		}
		if err != nil {
			return
		}
	}
}

// What the command wrote since the last read, waiting up to wait for something to come, and its code once it ended and all of it was read
func (r *running) read(ctx context.Context, wait time.Duration) (*protocolv1.TerminalOutput, error) {
	if runtime.GOOS == "wasip1" {
		// A module serves one call at a time, so it reads at once what the command has for it
		buffer := make([]byte, readMost)
		n, err := r.process.Read(buffer)
		out := &protocolv1.TerminalOutput{Data: buffer[:n]}
		switch {
		case errors.Is(err, io.EOF):
			out.Exited, out.Code = true, int32(r.process.Wait())
		case err != nil:
			return nil, err
		}
		return out, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		r.mu.Lock()
		if len(r.data) > 0 || r.over {
			n := min(len(r.data), readMost)
			out := &protocolv1.TerminalOutput{Data: bytes.Clone(r.data[:n])}
			r.data = r.data[n:]
			over, failed, rest := r.over, r.failed, len(r.data)
			r.mu.Unlock()
			if over && rest == 0 {
				if failed != nil {
					out.Data = append(out.Data, []byte("\n[reading the command failed: "+failed.Error()+"]")...)
				}
				out.Exited, out.Code = true, int32(r.process.Wait())
			}
			return out, nil
		}
		r.mu.Unlock()
		select {
		case <-r.nudge:
		case <-timer.C:
			return &protocolv1.TerminalOutput{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// A readying of a place as a command, its lines what it writes and its code 1 when it failed
type readying struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
	code   int
}

func (r *readying) Wait() int {
	<-r.done
	return r.code
}

func (r *readying) Kill(bool) error {
	r.cancel()
	return nil
}

func (t Terminal) bind() (*binding, error) {
	name, err := named("place for commands", "a name", strings.ToLower(t.Name))
	if err != nil {
		return nil, err
	}
	switch {
	case t.Create == nil:
		return nil, fmt.Errorf("place %s has no function that makes its environments", name)
	case t.Prepare != nil && strings.TrimSpace(t.Readies) == "":
		return nil, fmt.Errorf("place %s that readies itself needs to say what readying does", name)
	case (t.Switch == nil) != (t.Decide == nil):
		return nil, fmt.Errorf("place %s with images that change needs to say when one changed and to decide on it", name)
	case (t.Left == nil) != (t.Remove == nil):
		return nil, fmt.Errorf("place %s that lists what it left needs to remove it too", name)
	}
	spec := &protocolv1.TerminalBackend{Name: name, Title: t.Title, About: t.About, Where: t.Where, Remote: t.Remote, Container: t.Container,
		Isolated: t.Isolated, Home: strings.TrimSpace(t.Home), Cwd: strings.TrimSpace(t.Cwd), Secrets: variables(t.Secrets),
		Needs: variables(t.Needs), Mount: strings.TrimSpace(t.Mount), Shared: t.Shared, Remaps: t.Remaps, Readies: strings.TrimSpace(t.Readies),
		Image: strings.TrimSpace(t.Image), Streams: t.Streams, Doctor: t.Doctor != nil, Switches: t.Switch != nil, Recovers: t.Recovers,
		Idles: t.Idles, Wakes: t.Wakes, Leftovers: t.Left != nil, Sweeps: t.Sweep != nil, Files: t.Files, Heredoc: t.Heredoc, Sudo: t.Sudo}
	if t.Prepare == nil {
		spec.Readies = ""
	}
	held := &terminals{envs: map[string]*TerminalMade{}, procs: map[string]*running{}}
	held.ctx, held.cancel = context.WithCancel(context.Background())
	return &binding{noun: "place for commands", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return t.serve(ctx, held, name, request)
		}}, nil
}

// Lets go of every environment the place holds, each cleaned up as icebath would at its end, and stops every command, as the place is
// disposed or the extension unloads
func (t *terminals) release() {
	t.mu.Lock()
	envs, procs := t.envs, t.procs
	t.envs, t.procs = map[string]*TerminalMade{}, map[string]*running{}
	t.mu.Unlock()
	for _, r := range procs {
		r.process.Kill(true)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, made := range envs {
		made.Environment.Cleanup(ctx, false)
	}
	t.cancel()
}

// Environment of the id, or why icebath may make it again
func (t *terminals) env(id string) (*TerminalMade, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if made, ok := t.envs[id]; ok {
		return made, nil
	}
	return nil, wire.Unknown("no environment is open as %s", id)
}

// Environment of the id, no longer kept
func (t *terminals) take(id string) (*TerminalMade, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	made, ok := t.envs[id]
	if !ok {
		return nil, wire.Unknown("no environment is open as %s", id)
	}
	delete(t.envs, id)
	return made, nil
}

func (t *terminals) proc(id string) (*running, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.procs[id]; ok {
		return r, nil
	}
	return nil, wire.Unknown("no command runs as %s", id)
}

func (t *terminals) forget(id string) {
	t.mu.Lock()
	delete(t.procs, id)
	t.mu.Unlock()
}

// Serves one request of icebath to the place
func (t Terminal) serve(ctx context.Context, held *terminals, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.TerminalCreate:
		made, err := t.Create(ctx, TerminalSpec{Key: asked.GetKey(), Session: asked.GetSession(), Cwd: asked.GetCwd(), HostCwd: asked.GetHostCwd(),
			Folder: asked.GetFolder(), Timeout: asked.GetTimeout().AsDuration(), Probe: asked.GetProbe(), CPU: asked.GetCpu(),
			Memory: int(asked.GetMemory()), Disk: int(asked.GetDisk()), Persistent: asked.GetPersistent(), Image: asked.GetImage()})
		if err != nil {
			return nil, err
		}
		if made == nil || made.Environment == nil {
			return nil, fmt.Errorf("place %s did not return an environment", name)
		}
		if lacks := t.lacks(made.Environment); lacks != "" {
			made.Environment.Cleanup(ctx, true)
			return nil, fmt.Errorf("place %s says its environments %s, and the one it made can't", name, lacks)
		}
		held.mu.Lock()
		held.made++
		id := "environment" + strconv.Itoa(held.made)
		held.envs[id] = made
		held.mu.Unlock()
		return &protocolv1.TerminalCreated{Environment: id, Cwd: made.Cwd, Home: made.Home, Temp: made.Temp, Persistent: made.Persistent,
			SessionScoped: made.SessionScoped, HostFiles: made.HostFiles, Joined: made.Joined}, nil
	case *protocolv1.TerminalRun:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		process, err := made.Environment.Run(held.ctx, TerminalRun{Script: asked.GetScript(), Login: asked.GetLogin(),
			Timeout: asked.GetTimeout().AsDuration(), Stdin: asked.GetStdin(), Env: asked.GetEnv()})
		if err != nil {
			return nil, err
		}
		if process == nil {
			return nil, fmt.Errorf("place %s did not start a command", name)
		}
		return &protocolv1.TerminalProcess{Process: held.keep(process)}, nil
	case *protocolv1.TerminalRead:
		r, err := held.proc(asked.GetProcess())
		if err != nil {
			return nil, err
		}
		out, err := r.read(ctx, asked.GetWait().AsDuration())
		if out != nil && out.GetExited() {
			held.forget(asked.GetProcess())
		}
		return out, err
	case *protocolv1.TerminalKill:
		r, err := held.proc(asked.GetProcess())
		if err != nil {
			return nil, err
		}
		return nil, r.process.Kill(asked.GetForce())
	case *protocolv1.TerminalCleanup:
		made, err := held.take(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		return nil, made.Environment.Cleanup(ctx, asked.GetForce())
	case *protocolv1.TerminalPut:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		files, ok := made.Environment.(TerminalFiles)
		if !ok {
			break
		}
		return nil, files.Put(ctx, asked.GetPath(), asked.GetData(), asked.GetOffset(), fs.FileMode(asked.GetMode()).Perm())
	case *protocolv1.TerminalGet:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		files, ok := made.Environment.(TerminalFiles)
		if !ok {
			break
		}
		data, size, err := files.Get(ctx, asked.GetPath(), asked.GetOffset(), asked.GetLimit())
		if err != nil {
			return nil, err
		}
		return &protocolv1.TerminalBytes{Data: data, Size: size, End: asked.GetOffset()+int64(len(data)) >= size}, nil
	case *protocolv1.TerminalPrefix:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		streamer, ok := made.Environment.(TerminalStreamer)
		if !ok {
			break
		}
		argv, env, err := streamer.Prefix(ctx, asked.GetUser(), asked.GetInteractive())
		if err != nil {
			return nil, err
		}
		return &protocolv1.TerminalArgv{Argv: argv, Env: env}, nil
	case *protocolv1.TerminalRecover:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		recoverer, ok := made.Environment.(TerminalRecoverer)
		if !ok {
			return &protocolv1.Ready{}, nil
		}
		recovered, err := recoverer.Recover(ctx, asked.GetOutput())
		return &protocolv1.Ready{Ok: recovered}, err
	case *protocolv1.TerminalIdle:
		made, err := held.take(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		if idler, ok := made.Environment.(TerminalIdler); ok {
			return nil, idler.Idle(ctx)
		}
		return nil, made.Environment.Cleanup(ctx, false)
	case *protocolv1.TerminalWake:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		waker, ok := made.Environment.(TerminalWaker)
		if !ok {
			return &protocolv1.TerminalWoke{}, nil
		}
		recreated, err := waker.Wake(ctx)
		return &protocolv1.TerminalWoke{Recreated: recreated}, err
	case *protocolv1.TerminalPrepare:
		if t.Prepare == nil {
			break
		}
		lines, writer := io.Pipe()
		run, cancel := context.WithCancel(held.ctx)
		r := &readying{PipeReader: lines, cancel: cancel, done: make(chan struct{})}
		go func() {
			defer close(r.done)
			defer cancel()
			err := t.Prepare(run, asked.GetDir(), func(line string) { fmt.Fprintln(writer, line) })
			if err != nil {
				r.code = 1
				fmt.Fprintln(writer, err.Error())
			}
			writer.Close()
		}()
		return &protocolv1.TerminalProcess{Process: held.keep(r)}, nil
	case *protocolv1.TerminalDoctor:
		if t.Doctor == nil {
			break
		}
		checks, err := t.Doctor(ctx, asked.GetDir(), asked.GetRecent())
		out := &protocolv1.TerminalChecks{}
		for _, c := range checks {
			out.Checks = append(out.Checks, &protocolv1.TerminalCheck{Ok: c.OK, Label: c.Label, State: c.State, Detail: c.Detail, Fix: c.Fix,
				Setting: c.Setting})
		}
		if err != nil {
			out.Problem = err.Error()
		}
		return out, nil
	case *protocolv1.TerminalSwitch:
		if t.Switch == nil {
			return &protocolv1.TerminalSwitched{}, nil
		}
		change, err := t.Switch(ctx)
		if err != nil || change == nil {
			return &protocolv1.TerminalSwitched{}, err
		}
		return &protocolv1.TerminalSwitched{Current: change.Current, Target: change.Target, Sandboxes: change.Sandboxes}, nil
	case *protocolv1.TerminalDecide:
		if t.Decide == nil {
			break
		}
		change := asked.GetChange()
		image, err := t.Decide(ctx, TerminalChange{Current: change.GetCurrent(), Target: change.GetTarget(), Sandboxes: change.GetSandboxes()},
			asked.GetApprove())
		return &protocolv1.Text{Text: image}, err
	case *protocolv1.TerminalLeft:
		if t.Left == nil {
			return &protocolv1.TerminalLeftovers{}, nil
		}
		left, err := t.Left(ctx)
		if err != nil {
			return nil, err
		}
		out := &protocolv1.TerminalLeftovers{}
		for _, one := range left {
			out.Leftovers = append(out.Leftovers, &protocolv1.TerminalLeftover{Id: one.ID, Title: one.Title, Where: one.Where, Runs: one.Runs,
				Kept: one.Kept})
		}
		return out, nil
	case *protocolv1.TerminalRemove:
		if t.Remove == nil {
			break
		}
		return nil, t.Remove(ctx, asked.GetId())
	case *protocolv1.TerminalSweep:
		if t.Sweep == nil {
			return nil, nil
		}
		return nil, t.Sweep(ctx)
	}
	return nil, unserved("place for commands", name, request)
}

// What the environment lacks of what the place says its environments can do, as words that follow "says its environments". Empty when it
// lacks nothing
func (t Terminal) lacks(environment TerminalEnvironment) string {
	var lacking []string
	if _, ok := environment.(TerminalFiles); t.Files && !ok {
		lacking = append(lacking, "move files")
	}
	if _, ok := environment.(TerminalStreamer); t.Streams && !ok {
		lacking = append(lacking, "give an argv that runs inside them")
	}
	if _, ok := environment.(TerminalRecoverer); t.Recovers && !ok {
		lacking = append(lacking, "make a removed sandbox again")
	}
	if _, ok := environment.(TerminalIdler); t.Idles && !ok {
		lacking = append(lacking, "stop when idle")
	}
	if _, ok := environment.(TerminalWaker); t.Wakes && !ok {
		lacking = append(lacking, "ready themselves before each command")
	}
	return strings.Join(lacking, ", ")
}
